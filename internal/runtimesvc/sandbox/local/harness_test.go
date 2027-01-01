// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const fakeNPM = `log="$(dirname "$0")/npm.log"
echo "$@" >> "$log"
env >> "$(dirname "$0")/npm.env"
prefix=""; pkg=""
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) prefix="$2"; shift ;;
    --*) ;;
    install) ;;
    *) pkg="$1" ;;
  esac
  shift
done
name="${pkg%@*}"; version="${pkg##*@}"
case "$name" in
  @anthropic-ai/claude-code) cli=claude ;;
  @openai/codex) cli=codex ;;
  @earendil-works/pi-coding-agent) cli=pi ;;
  *) echo "unknown $name" >&2; exit 1 ;;
esac
if [ -n "$FAIL_CLI" ] && [ "$FAIL_CLI" = "$cli" ]; then echo "registry down" >&2; exit 1; fi
mkdir -p "$prefix/node_modules/.bin" "$prefix/node_modules/$name"
report="$version"
if [ "$cli" = claude ]; then report="pending"; touch "$prefix/node_modules/$name/install.cjs"; fi
printf '#!/bin/sh\necho "%s (fake)"\n' "$report" > "$prefix/node_modules/.bin/$cli"
chmod +x "$prefix/node_modules/.bin/$cli"
`

const fakeNode = `if [ "$1" = "--version" ]; then echo "${NODE_VERSION:-v22.19.0}"; exit 0; fi
dir="$(dirname "$1")"
version="$(basename "$(cd "$dir/../.." && cd .. && pwd)")"
version="${version##*@}"
printf '#!/bin/sh\necho "%s (Claude Code)"\n' "$version" > "$dir/../../.bin/claude"
`

func installer(t *testing.T) (*Installer, string) {
	t.Helper()
	tools := t.TempDir()
	script(t, tools, "node", fakeNode)
	script(t, tools, "npm", fakeNPM)
	for k, v := range map[string]string{"PATH": "/nowhere", "ANTHROPIC_API_KEY": "secret", "OPENAI_API_KEY": "secret", "PADDOCK_X": "1"} {
		t.Setenv(k, v)
	}
	return &Installer{Home: t.TempDir(), Path: tools + ":/usr/bin:/bin"}, tools
}

func TestPinnedVersions(t *testing.T) {
	hs, err := Pinned()
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 3 || hs[0].Name != "claude-code" || hs[0].Version == "" || hs[1].Name != "codex" || hs[1].Version == "" ||
		hs[2].Name != "pi" || hs[2].CLI != "pi" || hs[2].Package != "@earendil-works/pi-coding-agent" || hs[2].Version == "" {
		t.Fatalf("Pinned = %+v", hs)
	}
	if _, err := ParseVersions([]byte(`{"claude": "1"}`)); err == nil {
		t.Fatal("a missing codex version was accepted")
	}
	if _, err := ParseVersions([]byte(`{"claude": "1", "codex": "2"}`)); err == nil {
		t.Fatal("a missing pi version was accepted")
	}
}

func TestInstallHarnesses(t *testing.T) {
	inst, tools := installer(t)
	hs, err := ParseVersions([]byte(`{"claude": "1.2.3", "codex": "4.5.6", "pi": "7.8.9"}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := installAll(ctx, inst, hs)
	if err != nil || len(got) != 3 {
		t.Fatalf("installAll = %+v, %v", got, err)
	}
	if want := filepath.Join(inst.Home, "harnesses", "claude@1.2.3", "node_modules", ".bin", "claude"); hs[0].Bin(inst.Home) != want {
		t.Fatalf("claude bin %s, want %s", hs[0].Bin(inst.Home), want)
	}
	for _, h := range hs {
		if err := inst.Installed(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	env, _ := os.ReadFile(filepath.Join(tools, "npm.env"))
	if strings.Contains(string(env), "secret") || strings.Contains(string(env), "PADDOCK_X") {
		t.Fatalf("npm saw a key:\n%s", env)
	}
	log, _ := os.ReadFile(filepath.Join(tools, "npm.log"))
	if strings.Count(string(log), "install") != 3 || !strings.Contains(string(log), "@openai/codex@4.5.6") ||
		!strings.Contains(string(log), "@earendil-works/pi-coding-agent@7.8.9") {
		t.Fatalf("npm log:\n%s", log)
	}
	if _, err := installAll(ctx, inst, hs); err != nil {
		t.Fatal(err)
	}
	log, _ = os.ReadFile(filepath.Join(tools, "npm.log"))
	if strings.Count(string(log), "install") != 3 {
		t.Fatalf("installed harnesses were installed again:\n%s", log)
	}
	dirs := inst.PathDirs(got)
	if len(dirs) != 4 || dirs[0] != hs[0].BinDir(inst.Home) || dirs[3] != tools {
		t.Fatalf("PathDirs = %v", dirs)
	}
}

func TestInstallFailureLeavesNothing(t *testing.T) {
	inst, _ := installer(t)
	t.Setenv("FAIL_CLI", "codex")
	hs, _ := ParseVersions([]byte(`{"claude": "1.2.3", "codex": "4.5.6", "pi": "7.8.9"}`))
	got, err := installAll(context.Background(), inst, hs)
	if err == nil || len(got) != 2 || got[0].CLI != "claude" || got[1].CLI != "pi" || !strings.Contains(err.Error(), "registry down") {
		t.Fatalf("installAll = %+v, %v", got, err)
	}
	if _, err := os.Stat(hs[1].Dir(inst.Home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed install left %s: %v", hs[1].Dir(inst.Home), err)
	}
}

func TestInstallRejectsOldNodeAndWrongVersion(t *testing.T) {
	inst, _ := installer(t)
	t.Setenv("NODE_VERSION", "v22.18.9")
	hs, _ := ParseVersions([]byte(`{"claude": "1.2.3", "codex": "4.5.6", "pi": "7.8.9"}`))
	if err := inst.Install(context.Background(), hs[1]); err == nil || !strings.Contains(err.Error(), "Node 22.19") {
		t.Fatalf("Install with Node 20 = %v", err)
	}
	t.Setenv("NODE_VERSION", "")
	inst, tools := installer(t)
	script(t, tools, "npm", fakeNPM+`printf '#!/bin/sh\necho 9.9.9\n' > "$prefix/node_modules/.bin/$cli"`+"\n")
	if err := inst.Install(context.Background(), hs[1]); err == nil || !strings.Contains(err.Error(), "want 4.5.6") {
		t.Fatalf("Install of a wrong version = %v", err)
	}
}

func TestFindDaemon(t *testing.T) {
	dir := t.TempDir()
	onPath := script(t, dir, "paddockd", "exit 0\n")
	explicit := script(t, dir, "my-paddockd", "exit 0\n")
	env := func(v string) func(string) string { return func(string) string { return v } }
	if got, err := FindDaemon(env(explicit), dir); err != nil || got != explicit {
		t.Fatalf("PADDOCK_DAEMON_BIN: %s, %v", got, err)
	}
	if _, err := FindDaemon(env(filepath.Join(dir, "nope")), dir); err == nil {
		t.Fatal("a missing PADDOCK_DAEMON_BIN was accepted")
	}
	if got, err := FindDaemon(env(""), dir); err != nil || got != onPath {
		t.Fatalf("PATH: %s, %v", got, err)
	}
	if _, err := FindDaemon(env(""), t.TempDir()); err == nil {
		t.Fatal("no paddockd anywhere was accepted")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	beside := script(t, filepath.Dir(exe), "paddockd", "exit 0\n")
	defer os.Remove(beside)
	if got, err := FindDaemon(env(""), dir); err != nil || got != beside {
		t.Fatalf("beside: %s, %v", got, err)
	}
}

func TestInstallerPathFindsToolsAndReplacesPATH(t *testing.T) {
	inst, tools := installer(t)
	t.Setenv("PADDOCK_DATABASE_URL", "postgres://x")
	hs, _ := ParseVersions([]byte(`{"claude": "1.2.3", "codex": "4.5.6", "pi": "7.8.9"}`))
	got, err := installAll(context.Background(), inst, hs)
	if err != nil || len(got) != 3 {
		t.Fatalf("installAll = %+v, %v", got, err)
	}
	if n := len(inst.InstalledOf(context.Background(), hs)); n != 3 {
		t.Fatalf("InstalledOf = %d", n)
	}
	env, _ := os.ReadFile(filepath.Join(tools, "npm.env"))
	if !strings.Contains(string(env), "PATH="+inst.Path+"\n") || strings.Contains(string(env), "/nowhere") ||
		strings.Contains(string(env), "secret") || strings.Contains(string(env), "PADDOCK_") {
		t.Fatalf("npm environment:\n%s", env)
	}
	if dirs := inst.PathDirs(got); len(dirs) != 4 || dirs[3] != tools {
		t.Fatalf("PathDirs = %v", dirs)
	}
	if err := (&Installer{Home: inst.Home, Path: t.TempDir()}).CheckNode(context.Background()); err == nil {
		t.Fatal("found node on a PATH without it")
	}
}

func installAll(ctx context.Context, i *Installer, hs []Harness) ([]Harness, error) {
	var ok []Harness
	var errs []error
	for _, h := range hs {
		if err := i.Install(ctx, h); err != nil {
			errs = append(errs, err)
			continue
		}
		ok = append(ok, h)
	}
	return ok, errors.Join(errs...)
}
