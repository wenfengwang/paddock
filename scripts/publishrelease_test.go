// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fakeAWS = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$FAKE_S3/.calls"
args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --endpoint-url | --cache-control | --content-type) printf '%s %s\n' "$1" "$2" >>"$FAKE_S3/.calls"; shift 2 ;;
    --only-show-errors) shift ;;
    *) args+=("$1"); shift ;;
  esac
done
set -- "${args[@]}"
obj() { printf '%s/%s' "$FAKE_S3" "${1#s3://}"; }
case "$1 $2" in
  "s3api head-object")
    [[ -f "$FAKE_S3/$4/$6" ]] || { echo "Not Found" >&2; exit 254; } ;;
  "s3 cp")
    if [[ "$3" == s3://* ]]; then
      [[ -f "$(obj "$3")" ]] || { echo "Not Found" >&2; exit 1; }
      if [[ "$4" == - ]]; then cat "$(obj "$3")"; else mkdir -p "$(dirname "$4")"; cp "$(obj "$3")" "$4"; fi
    else
      mkdir -p "$(dirname "$(obj "$4")")"
      cp "$3" "$(obj "$4")"
    fi ;;
  *) echo "fake aws: unsupported $*" >&2; exit 2 ;;
esac
`

type fakeS3 struct {
	t    *testing.T
	dir  string
	path string
}

func newFakeS3(t *testing.T) fakeS3 {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "aws"), []byte(fakeAWS), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeS3{t: t, dir: t.TempDir(), path: bin + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func (f fakeS3) run(args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{"publish-release.sh"}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+f.path, "FAKE_S3="+f.dir, "R2_ENDPOINT=https://r2.example", "R2_BUCKET=releases")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f fakeS3) read(key string) string {
	b, err := os.ReadFile(filepath.Join(f.dir, "releases", key))
	if err != nil {
		f.t.Fatalf("%s: %v", key, err)
	}
	return string(b)
}

func (f fakeS3) calls() string {
	b, _ := os.ReadFile(filepath.Join(f.dir, ".calls"))
	return string(b)
}

func cliRelease(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	var sums []string
	for _, bin := range []string{"paddock", "paddockd", "paddock-admin"} {
		for _, p := range platforms {
			data := bin + " " + version + " " + p
			if err := os.WriteFile(filepath.Join(dir, bin+"-"+p), []byte(data), 0o755); err != nil {
				t.Fatal(err)
			}
			sums = append(sums, fmt.Sprintf("%x  %s-%s", sha256.Sum256([]byte(data)), bin, p))
		}
	}
	draft := []byte("local: {}")
	if err := os.WriteFile(filepath.Join(dir, "paddock-models.yaml"), draft, 0o644); err != nil {
		t.Fatal(err)
	}
	sums = append(sums, fmt.Sprintf("%x  paddock-models.yaml", sha256.Sum256(draft)))
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Join(sums, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPublishCLI(t *testing.T) {
	s3 := newFakeS3(t)
	if out, err := s3.run("cli", "0.0.2", cliRelease(t, "0.0.2")); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	if s3.read("paddock/v0.0.2/paddock-admin-linux-arm64") != "paddock-admin 0.0.2 linux-arm64" || s3.read("paddock/v0.0.2/paddock-models.yaml") != "local: {}" {
		t.Error("missing the offline admin tool or its draft")
	}
	if got := s3.read("paddock/v0.0.2/paddockd-linux-arm64"); got != "paddockd 0.0.2 linux-arm64" {
		t.Errorf("paddockd-linux-arm64 = %q", got)
	}
	if got := s3.read("paddock/latest.json"); got != `{"version":"0.0.2"}`+"\n" {
		t.Errorf("latest.json = %q", got)
	}
	want, _ := os.ReadFile("install.sh")
	if s3.read("install.sh") != string(want) {
		t.Error("install.sh differs from scripts/install.sh")
	}
	calls := s3.calls()
	for _, want := range []string{
		"--endpoint-url https://r2.example",
		"--cache-control public, max-age=31536000, immutable",
		"--cache-control public, max-age=60",
		"--content-type application/json",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	order := []string{"paddock/v0.0.2/paddock-darwin-amd64", "paddock/v0.0.2/SHA256SUMS", "s3://releases/install.sh", "paddock/latest.json"}
	last := -1
	for _, key := range order {
		i := strings.LastIndex(calls, key+"\n")
		if i < 0 || i < last {
			t.Errorf("%s uploaded before an object that must precede it:\n%s", key, calls)
		}
		last = i
	}

	if out, err := s3.run("cli", "0.0.2", cliRelease(t, "0.0.2")); err == nil || !strings.Contains(out, "immutable") {
		t.Fatalf("an existing version was overwritten: %v\n%s", err, out)
	}

	if out, err := s3.run("cli", "0.0.1", cliRelease(t, "0.0.1")); err != nil {
		t.Fatalf("publish an older version: %v\n%s", err, out)
	}
	if got := s3.read("paddock/latest.json"); got != `{"version":"0.0.2"}`+"\n" {
		t.Errorf("an older release moved latest.json to %q", got)
	}
	if out, err := s3.run("cli", "0.0.10", cliRelease(t, "0.0.10")); err != nil {
		t.Fatalf("publish 0.0.10: %v\n%s", err, out)
	}
	if got := s3.read("paddock/latest.json"); got != `{"version":"0.0.10"}`+"\n" {
		t.Errorf("latest.json = %q after 0.0.10", got)
	}

	bad := cliRelease(t, "0.0.11")
	if err := os.WriteFile(filepath.Join(bad, "paddock-linux-amd64"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := s3.run("cli", "0.0.11", bad); err == nil {
		t.Fatalf("a release failing its own SHA256SUMS was published:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(s3.dir, "releases", "paddock", "v0.0.11")); err == nil {
		t.Error("objects of a failed release were uploaded")
	}
	for _, args := range [][]string{{"cli", "v0.0.3", bad}, {"cli", "0.0.3"}, {"other"}} {
		if out, err := s3.run(args...); err == nil {
			t.Errorf("%v was accepted:\n%s", args, out)
		}
	}
}

func TestPublishGo(t *testing.T) {
	if testing.Short() {
		t.Skip("runs modproxy")
	}
	root := t.TempDir()
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "lib", "go.mod"), "module example.com/lib\n\ngo 1.22\n")
	write(filepath.Join(root, "lib", "lib.go"), "package lib\n")
	write(filepath.Join(root, "client", "go.mod"), "module example.com/client\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n")
	write(filepath.Join(root, "client", "client.go"), "package client\n\nimport _ \"example.com/lib\"\n")
	s3 := newFakeS3(t)
	write(filepath.Join(s3.dir, "releases", "go", "example.com", "lib", "@v", "list"), "v0.0.1\n")
	mods := []string{"example.com/lib=" + filepath.Join(root, "lib"), "example.com/client=" + filepath.Join(root, "client")}
	args := append([]string{"go", "0.0.2", "2026-11-23T05:00:00Z"}, mods...)
	if out, err := s3.run(args...); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	if got := s3.read("go/example.com/lib/@v/list"); got != "v0.0.1\nv0.0.2\n" {
		t.Errorf("lib list = %q", got)
	}
	if got := s3.read("go/example.com/client/@v/v0.0.2.mod"); !strings.Contains(got, "require example.com/lib v0.0.2") || strings.Contains(got, "replace") {
		t.Errorf("client mod = %q", got)
	}
	for _, key := range []string{"go/example.com/client/@v/v0.0.2.zip", "go/example.com/client/@v/v0.0.2.info", "go/example.com/client/@v/list"} {
		s3.read(key)
	}
	calls := s3.calls()
	if strings.LastIndex(calls, "go/example.com/client/@v/list\n") < strings.LastIndex(calls, "go/example.com/client/@v/v0.0.2.zip\n") {
		t.Errorf("the list was uploaded before the zip:\n%s", calls)
	}
	if out, err := s3.run(args...); err == nil || !strings.Contains(out, "immutable") {
		t.Fatalf("an existing module version was overwritten: %v\n%s", err, out)
	}
}
