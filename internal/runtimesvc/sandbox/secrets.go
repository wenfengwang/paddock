// SPDX-License-Identifier: AGPL-3.0-only

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	SecretsPath = "/" + secretenv.File
)

const ScriptRoot = "${PADDOCK_ROOT%/}"

var audienceRE = regexp.MustCompile(`^[a-z]+$`)

func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// UploadPath is a new name for an upload, in the directory of the sandbox that only root can enter.
func UploadPath() string { return sandboxlayout.CredentialsDir + "upload." + ids.New("w") }

// Files are what the runtime writes into a sandbox for its daemon.
type Files struct {
	Env     []string // none: the daemon keeps the environment that it has
	Keys    string
	Secrets Secrets
}

// Upload has the provider inject what it can, and puts a script into the sandbox that writes the files. Run runs it.
func (f Files) Upload(ctx context.Context, p Provider, id string) (path string, err error) {
	if f.Secrets, err = p.Inject(ctx, id, f.Secrets); err != nil {
		return "", fmt.Errorf("inject the sandbox's secrets: %w", err)
	}
	script, err := f.script()
	if err == nil {
		path, err = p.Upload(ctx, id, []byte(script))
	}
	if err != nil {
		return "", fmt.Errorf("upload the daemon's files: %w", err)
	}
	return path, nil
}

// script writes the files, each of them whole. The shell has read all of it before it runs the first command, which removes
// it from the sandbox, with every upload that was never run.
func (f Files) script() (string, error) {
	file := secretenv.Secrets{Credentials: []secretenv.Credential{}, Secrets: []secretenv.Secret{}}
	b := &strings.Builder{}
	b.WriteString(`{ rm -f -- "${0%.*}".*
put() { [ -d "${2%/*}" ] || mkdir -p -- "${2%/*}" && umask "$1" && printf %s "$3" >"$2.$$" && [ ! -d "$2" ] && mv -f -- "$2.$$" "$2" || exit; }
`)
	put := func(umask, path, data string) {
		fmt.Fprintf(b, "put %s \"%s%s\" %s\n", umask, ScriptRoot, path, Quote(data))
	}
	if len(f.Env) > 0 {
		b.WriteString("e=\n")
		for _, kv := range f.Env {
			if _, file, _ := strings.Cut(kv, "="); path.IsAbs(file) {
				fmt.Fprintf(b, "[ ! -e \"%s\"%s ] || ", ScriptRoot, Quote(file))
			}
			fmt.Fprintf(b, "e=\"$e\"%s\n", Quote(kv+"\n"))
		}
		fmt.Fprintf(b, "put 022 \"%s%s\" \"$e\"\n", ScriptRoot, sandboxlayout.DaemonEnv)
	}
	put("022", sandboxlayout.RuntimeKeys, f.Keys)
	keep := ""
	for _, c := range f.Secrets.Credentials {
		if !audienceRE.MatchString(c.Audience) {
			return "", fmt.Errorf("credential audience %q", c.Audience)
		}
		file.Credentials = append(file.Credentials, secretenv.Credential{Audience: c.Audience, Host: c.Host, Injected: c.Injected})
		if !c.Injected {
			keep += c.Audience + " "
			put("077", sandboxlayout.CredentialsDir+c.Audience, c.Token)
		}
	}
	for _, s := range f.Secrets.Bound {
		sec := secretenv.Secret{Name: s.Name, Value: secretenv.Placeholder(s.Name), Hosts: []secretenv.Host{}}
		if len(s.Headers) == 0 {
			sec.Value = s.Value
		}
		for _, h := range s.Headers {
			if !h.Injected {
				sec.Value = s.Value
			}
			sec.Hosts = append(sec.Hosts, secretenv.Host{Host: h.Host, Header: h.Header, Auth: h.Auth, Username: h.Username, Injected: h.Injected})
		}
		file.Secrets = append(file.Secrets, sec)
	}
	data, err := json.Marshal(file)
	if err != nil {
		return "", fmt.Errorf("encode %s: %w", SecretsPath, err)
	}
	put("077", SecretsPath, string(data))
	fmt.Fprintf(b, `for f in "%s%s"*; do case " %s" in *" ${f##*/} "*) ;; *) rm -f -- "$f" || exit ;; esac; done
exit 0; }
`, ScriptRoot, sandboxlayout.CredentialsDir, keep)
	return b.String(), nil
}

// Run is a script that runs an uploaded one, and then another one if that has ended well.
func Run(upload, then string) string { return `sh "` + ScriptRoot + upload + `" || exit` + "\n" + then }
