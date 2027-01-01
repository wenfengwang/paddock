// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestResolveHome(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := ResolveHome(dir)
	if err != nil || h.Dir != dir {
		t.Fatalf("home = %+v, %v", h, err)
	}
	h, err = ResolveHome("")
	if err != nil || !strings.HasSuffix(h.Dir, string(os.PathSeparator)+".paddock") {
		t.Fatalf("default home = %+v, %v", h, err)
	}
}

func TestResolveHomeResolvesSymlinks(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		link:                          real,
		filepath.Join(link, "a", "b"): filepath.Join(real, "a", "b"),
	} {
		h, err := ResolveHome(in)
		if err != nil || h.Dir != want {
			t.Errorf("ResolveHome(%q) = %+v, %v; want %q", in, h, err, want)
		}
	}
}

func TestLockIsExclusive(t *testing.T) {
	h := Home{Dir: t.TempDir()}
	l, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.lock(); !errors.Is(err, ErrRunning) {
		t.Fatalf("second lock = %v", err)
	}
	child, err := syscall.Dup(int(l.Fd())) // as one has it between its fork and its exec
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(child)
	l.Close()
	l, err = h.lock()
	if err != nil {
		t.Fatalf("lock after release = %v", err)
	}
	l.Close()
}

func TestRunningIsWhoHoldsTheLock(t *testing.T) {
	h := Home{Dir: t.TempDir()}
	is := func(want bool, when string) {
		t.Helper()
		pid, st, ok := h.running()
		if ok != want || ok && (pid != os.Getpid() || st.BaseURL != "http://127.0.0.1:8080") {
			t.Fatalf("%s: running = %d %+v %v", when, pid, st, ok)
		}
	}
	is(false, "a new home")
	l, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	is(false, "a start that installs")
	if _, err := Start(context.Background(), StartOptions{Home: h.Dir, Getenv: os.Getenv}); err == nil || !strings.Contains(err.Error(), "another paddock server start is at work") {
		t.Fatalf("a start during another = %v", err)
	}
	if err := h.write(state{BaseURL: "http://127.0.0.1:8080"}); err != nil {
		t.Fatal(err)
	}
	is(true, "a server")
	l.Close()
	is(false, "a server that was killed, whose number is another process's now")

	l, err = h.lock()
	if err != nil {
		t.Fatal(err)
	}
	is(false, "the next start")
	l.Close()

	stop := make(chan struct{})
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		for {
			select {
			case <-stop:
				return
			default:
				h.running()
			}
		}
	}()
	for i := 0; i < 200; i++ {
		l, err := h.lock()
		if err != nil {
			close(stop)
			<-checked
			t.Fatalf("lock %d failed while running checked: %v", i, err)
		}
		l.Close()
	}
	close(stop)
	<-checked
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInstallHarnesses(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-value")
	t.Setenv("OPENAI_API_KEY", "test-openai-value")
	h := Home{Dir: t.TempDir()}
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "node"), `
if [ "$1" = "--version" ]; then echo v22.19.0; exit 0; fi
exit 0
`)
	writeScript(t, filepath.Join(bin, "npm"), `
env > "$(dirname "$0")/npm.env"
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
name=claude
case "$pkg" in @openai/codex@*) name=codex ;; @earendil-works/pi-coding-agent@*) name=pi ;; esac
version="${pkg##*@}"
if [ "$name" = codex ]; then echo "registry unreachable" >&2; exit 1; fi
mkdir -p "$prefix/node_modules/.bin"
printf '#!/bin/sh\necho "%s (Claude Code)"\n' "$version" > "$prefix/node_modules/.bin/$name"
chmod +x "$prefix/node_modules/.bin/$name"
`)
	path := bin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	installed, warnings := h.InstallHarnesses(context.Background(), path)
	if len(installed) != 2 || installed[0].CLI != "claude" || installed[1].CLI != "pi" {
		t.Fatalf("installed %+v", installed)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "codex") || !strings.Contains(warnings[0], "registry unreachable") {
		t.Fatalf("warnings %q", warnings)
	}
	if got := h.InstalledHarnesses(); len(got) != 2 || got[0].CLI != "claude" || got[1].CLI != "pi" {
		t.Fatalf("InstalledHarnesses = %+v", got)
	}
	npmEnv, err := os.ReadFile(filepath.Join(bin, "npm.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		if strings.Contains(string(npmEnv), name+"=") {
			t.Errorf("npm ran with %s in its environment", name)
		}
	}
	if !strings.Contains(string(npmEnv), "PATH="+path) {
		t.Error("npm ran without the given PATH")
	}
	dirs := h.installer(path).PathDirs(h.InstalledHarnesses())
	if len(dirs) != 3 || dirs[0] != pinned()[0].BinDir(h.Dir) || dirs[2] != bin {
		t.Fatalf("harness path %q", dirs)
	}
}

func TestOldNodeIsRefused(t *testing.T) {
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "node"), "echo v20.1.0\n")
	h := Home{Dir: t.TempDir()}
	installed, warnings := h.InstallHarnesses(context.Background(), bin)
	if len(installed) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "Node 22") {
		t.Fatalf("InstallHarnesses with Node 20 = %+v, %q", installed, warnings)
	}
	if err := h.installer(t.TempDir()).CheckNode(context.Background()); err == nil {
		t.Fatal("no node accepted")
	}
}
