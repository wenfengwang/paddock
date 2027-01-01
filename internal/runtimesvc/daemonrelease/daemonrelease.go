// SPDX-License-Identifier: AGPL-3.0-only

package daemonrelease

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const URLKey = "runtime.daemon_releases_url"

const CheckScript = `v="$(readlink "` + sandbox.ScriptRoot + sandboxlayout.CurrentDir + `")" || exit 3
printf '%s\n' "$v"
sha256sum "` + sandbox.ScriptRoot + sandboxlayout.BinDir + `/$v/paddockd" 2>/dev/null | cut -d ' ' -f 1
exit 0`

const staged = ".paddockd.new"

var versionRE = regexp.MustCompile(`^[0-9A-Za-z.+-]+$`)

func validVersion(v string) bool { return versionRE.MatchString(v) && v != "." && v != ".." }

type Releases struct {
	base   string
	client *http.Client
	hashes sync.Map
}

func New(base string, client *http.Client) *Releases { return &Releases{base: base, client: client} }

func URL(base, version string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(version) + "/paddockd"
}

// Current is the release that a deployment's file names for its daemons, empty without one.
func Current(base, version string) *linkv1.DaemonRelease {
	if version == "" {
		return &linkv1.DaemonRelease{}
	}
	return &linkv1.DaemonRelease{Version: version, Url: URL(base, version)}
}

// download writes the release's paddockd to w, and remembers its checksum.
func (r *Releases) download(ctx context.Context, version string, w io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, URL(r.base, version), nil)
	if err != nil {
		return "", fmt.Errorf("paddockd %s: %w", version, err)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download paddockd %s: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", &sandbox.Refused{Reason: fmt.Sprintf("paddockd %s is not published: status 404; restore this release or correct %s", version, URLKey)}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download paddockd %s: status %d", version, resp.StatusCode)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(h, w), resp.Body); err != nil {
		return "", fmt.Errorf("download paddockd %s: %w", version, err)
	}
	hash := hex.EncodeToString(h.Sum(nil))
	r.hashes.Store(version, hash)
	return hash, nil
}

func (r *Releases) hash(ctx context.Context, version string) (string, error) {
	if h, ok := r.hashes.Load(version); ok {
		return h.(string), nil
	}
	return r.download(ctx, version, io.Discard)
}

const StopScript = `(for i in $(seq 50); do pkill -KILL -f "^` + sandbox.ScriptRoot + sandboxlayout.BinDir + `/" || exit 0; sleep 0.1; done; exit 1)`

// SuperviseScript starts the daemon's supervisor. With a wake number it prints the one before it; every try of the same
// start of the sandbox gives the same id, and prints the same.
func SuperviseScript(paddockd string, wake int64, id string, restart bool) string {
	command := paddockd + " supervise"
	if restart {
		command = paddockd + " restart"
	}
	if wake > 0 {
		command = fmt.Sprintf("%s=%s %s --wake=%d", sandboxlayout.WakeIDEnv, id, command, wake)
	}
	return command
}

func SandboxScript(paddockd string) string {
	r := sandbox.ScriptRoot
	return fmt.Sprintf(`m=; for t in setpriv flock setsid; do command -v $t >/dev/null || m="$m $t"; done
[ -z "$m" ] || { echo "the sandbox service needs$m" >&2; exit 3; }
l="%[1]s%[2]s"; d="%[1]s%[3]s/sandbox"; mkdir -p "${l%%/*}" "$d" && touch "$l" || exit 1
flock -n -s "$l" true || exit 0
if [ "$(id -u)" = 0 ] && [ -z "%[1]s" ]; then
  chown %[4]s "$l" "$d" || exit 1
  setsid setpriv --reuid=%[4]s --regid=%[4]s --init-groups env HOME=%[5]s USER=%[4]s LOGNAME=%[4]s %[6]s sandbox </dev/null >/dev/null 2>&1 &
else
  setsid %[6]s sandbox </dev/null >/dev/null 2>&1 &
fi`, r, sandboxlayout.SandboxLock, sandboxlayout.LogDir, sandboxlayout.User, sandboxlayout.UserHome, paddockd)
}

// InstallScript copies an upload beside the installed binary, and puts the copy in its place when it is the release.
func InstallScript(version, hash, upload string) string {
	return fmt.Sprintf(`u="%[1]s%[2]s"; mkdir -p "%[1]s%[3]s" && cd "%[1]s%[3]s" && cat "$u" >%[4]s; rm -f "$u"
echo '%[5]s  %[4]s' | sha256sum -c --status && chmod 0755 %[4]s && mv -f %[4]s paddockd || { rm -f %[4]s; exit 1; }`,
		sandbox.ScriptRoot, upload, path.Join(sandboxlayout.BinDir, version), staged, hash)
}

func (r *Releases) Check(ctx context.Context, p sandbox.Provider, id string) error {
	res, err := p.RunRoot(ctx, id, CheckScript)
	if err != nil {
		return err
	}
	version, got, _ := strings.Cut(strings.TrimSpace(res.Stdout), "\n")
	switch {
	case res.ExitCode == 3, res.ExitCode == 0 && !validVersion(version):
		return &sandbox.Refused{Reason: "the link " + sandboxlayout.CurrentDir + " in the sandbox names no release of paddockd",
			Err: fmt.Errorf("check paddockd: %s names no release: %q %s", sandboxlayout.CurrentDir, version, strings.TrimSpace(res.Stderr))}
	case res.ExitCode != 0:
		return fmt.Errorf("check paddockd: %w", res.Failed())
	}
	want, err := r.hash(ctx, version)
	if err != nil || got == want {
		return err
	}
	var release bytes.Buffer
	want, err = r.download(ctx, version, &release)
	if err != nil || got == want {
		return err
	}
	slog.WarnContext(ctx, "daemonrelease: reinstalling paddockd", "version", version, "found_sha256", got, "sha256", want)
	upload, err := p.Upload(ctx, id, release.Bytes())
	if err == nil {
		res, err = p.RunRoot(ctx, id, StopScript+" || exit\n"+InstallScript(version, want, upload))
	}
	if err = cmp.Or(err, res.Failed()); err != nil {
		return fmt.Errorf("reinstall paddockd %s: %w", version, err)
	}
	return nil
}
