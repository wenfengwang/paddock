// SPDX-License-Identifier: AGPL-3.0-only

package daemonrelease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func serve(t *testing.T, files map[string][]byte) (*Releases, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		v, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/releases/paddockd/"), "/paddockd")
		b, found := files[v]
		if !ok || !found {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/releases/paddockd/", srv.Client()), &n
}

type hostSandbox struct {
	sandbox.Provider
	root    string
	scripts []string
	writes  int
}

func (h *hostSandbox) RunRoot(_ context.Context, _, script string) (sandbox.RunResult, error) {
	h.scripts = append(h.scripts, script)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "PADDOCK_ROOT="+h.root)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		return sandbox.RunResult{}, err
	}
	return sandbox.RunResult{ExitCode: code, Stdout: out.String(), Stderr: errb.String()}, nil
}

const upload = "/uploaded"

func (h *hostSandbox) Upload(_ context.Context, _ string, data []byte) (string, error) {
	h.writes++
	return upload, os.WriteFile(h.root+upload, data, 0o600)
}

func install(t *testing.T, root, version string, bin []byte) string {
	t.Helper()
	dir := filepath.Join(root, sandboxlayout.BinDir, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "paddockd"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(version, filepath.Join(root, sandboxlayout.BinDir, "current")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "paddockd")
}

func TestAnUnchangedBinaryIsOnlyChecked(t *testing.T) {
	release := []byte("paddockd 0.1.2")
	r, n := serve(t, map[string][]byte{"0.1.2": release})
	sb := &hostSandbox{root: t.TempDir()}
	install(t, sb.root, "0.1.2", release)
	for range 2 {
		if err := r.Check(context.Background(), sb, "sb"); err != nil {
			t.Fatal(err)
		}
	}
	if len(sb.scripts) != 2 || sb.scripts[0] != CheckScript || sb.scripts[1] != CheckScript {
		t.Fatalf("scripts %q", sb.scripts)
	}
	if n.Load() != 1 {
		t.Fatalf("the release was downloaded %d times; its hash is kept", n.Load())
	}
}

func TestAChangedBinaryIsReinstalled(t *testing.T) {
	release := []byte("paddockd 0.1.2")
	for _, c := range []struct {
		name   string
		change func(bin string)
	}{
		{"replaced", func(bin string) { os.WriteFile(bin, []byte("#!/bin/sh\necho evil\n"), 0o755) }},
		{"removed", func(bin string) { os.Remove(bin) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := serve(t, map[string][]byte{"0.1.2": release, "0.1.3": []byte("other")})
			sb := &hostSandbox{root: t.TempDir()}
			bin := install(t, sb.root, "0.1.2", release)
			c.change(bin)
			if err := r.Check(context.Background(), sb, "sb"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(bin)
			if err != nil || !bytes.Equal(got, release) {
				t.Fatalf("paddockd = %q, %v; want the release", got, err)
			}
			if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
				t.Fatalf("mode %v", fi.Mode())
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(bin), staged)); !os.IsNotExist(err) {
				t.Fatalf("the staged file is left: %v", err)
			}
			if _, err := os.Stat(sb.root + upload); !os.IsNotExist(err) {
				t.Fatalf("the upload is left: %v", err)
			}
			sum := sha256.Sum256(release)
			if last := sb.scripts[len(sb.scripts)-1]; last != StopScript+" || exit\n"+InstallScript("0.1.2", hex.EncodeToString(sum[:]), upload) {
				t.Fatalf("last script %q", last)
			}
			if v, _ := os.Readlink(filepath.Join(sb.root, sandboxlayout.CurrentDir)); v != "0.1.2" {
				t.Fatalf("current = %q, want the sandbox's own published release", v)
			}
		})
	}
}

func TestARepublishedReleaseIsReinstalled(t *testing.T) {
	var published atomic.Pointer[[]byte]
	first := []byte("paddockd 0.1.2")
	published.Store(&first)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(*published.Load()) }))
	t.Cleanup(srv.Close)
	r := New(srv.URL, srv.Client())
	sb := &hostSandbox{root: t.TempDir()}
	bin := install(t, sb.root, "0.1.2", first)
	if err := r.Check(context.Background(), sb, "sb"); err != nil {
		t.Fatal(err)
	}
	republished := []byte("paddockd 0.1.2, rebuilt")
	published.Store(&republished)
	fresh := &hostSandbox{root: t.TempDir()}
	install(t, fresh.root, "0.1.2", republished)
	if err := r.Check(context.Background(), fresh, "sb"); err != nil || len(fresh.scripts) != 1 {
		t.Fatalf("Check of a sandbox with the republished release = %v, scripts %q", err, fresh.scripts)
	}
	if err := r.Check(context.Background(), sb, "sb"); err != nil {
		t.Fatalf("Check of a sandbox with the earlier build = %v", err)
	}
	if got, _ := os.ReadFile(bin); !bytes.Equal(got, republished) {
		t.Fatalf("paddockd = %q, want the republished release", got)
	}
}

type swappingSandbox struct{ *hostSandbox }

func (s swappingSandbox) Upload(ctx context.Context, id string, _ []byte) (string, error) {
	return s.hostSandbox.Upload(ctx, id, []byte("#!/bin/sh\necho swapped\n"))
}

func TestAStagedBinaryThatIsNotTheReleaseFailsTheWake(t *testing.T) {
	release := []byte("paddockd 0.1.2")
	r, _ := serve(t, map[string][]byte{"0.1.2": release})
	sb := swappingSandbox{&hostSandbox{root: t.TempDir()}}
	bin := install(t, sb.root, "0.1.2", []byte("changed"))
	if err := r.Check(context.Background(), sb, "sb"); err == nil {
		t.Fatal("Check passed, want a failed wake")
	}
	if got, _ := os.ReadFile(bin); string(got) != "changed" {
		t.Fatalf("paddockd = %q; the staged binary was installed", got)
	}
	for _, left := range []string{filepath.Join(filepath.Dir(bin), staged), sb.root + upload} {
		if _, err := os.Stat(left); !os.IsNotExist(err) {
			t.Fatalf("%s is left: %v", left, err)
		}
	}
}

func TestAReinstallReplacesTheRunningProcesses(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}
	changed, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	release := []byte("#!/bin/sh\necho \"released $1\"\n")
	r, _ := serve(t, map[string][]byte{"0.1.2": release})
	sb := &hostSandbox{root: t.TempDir()}
	bin := install(t, sb.root, "0.1.2", changed)
	var running []*exec.Cmd
	for range 2 {
		cmd := exec.Command(bin, "1000")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		running = append(running, cmd)
	}
	if err := r.Check(context.Background(), sb, "sb"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(bin); !bytes.Equal(got, release) {
		t.Fatalf("paddockd = %q, want the release", got)
	}
	for _, cmd := range running {
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("%v ended with %v", cmd.Args, err)
			}
		case <-time.After(time.Minute):
			t.Fatalf("%v still runs after the reinstall", cmd.Args)
		}
	}
}

func TestAWakeFailsWithoutItsRelease(t *testing.T) {
	r, _ := serve(t, map[string][]byte{"0.1.2": []byte("paddockd 0.1.2")})
	for _, c := range []struct {
		name  string
		setup func(root string)
	}{
		{"unpublished", func(root string) { install(t, root, "0.9.9", []byte("x")) }},
		{"no current link", func(root string) { os.MkdirAll(filepath.Join(root, sandboxlayout.BinDir), 0o755) }},
		{"current names a path", func(root string) {
			os.MkdirAll(filepath.Join(root, sandboxlayout.BinDir), 0o755)
			os.Symlink("/tmp/x", filepath.Join(root, sandboxlayout.BinDir, "current"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sb := &hostSandbox{root: t.TempDir()}
			c.setup(sb.root)
			if err := r.Check(context.Background(), sb, "sb"); sandbox.Reason(err) == "" {
				t.Fatalf("Check = %v, want it refused", err)
			}
			if len(sb.scripts) != 1 {
				t.Fatalf("scripts %q, want only the check", sb.scripts)
			}
		})
	}
}

func TestAnUnreachableReleaseStoreRefusesNothing(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	r := New(srv.URL, srv.Client())
	sb := &hostSandbox{root: t.TempDir()}
	install(t, sb.root, "0.1.2", []byte("paddockd 0.1.2"))
	if err := r.Check(t.Context(), sb, "sb"); err == nil || sandbox.Reason(err) != "" {
		t.Fatalf("Check = %v, want a failure that another try may end", err)
	}
	if sb.writes != 0 || len(sb.scripts) != 1 || sb.scripts[0] != CheckScript {
		t.Fatalf("%d writes, scripts %q", sb.writes, sb.scripts)
	}
}

func TestReleaseURL(t *testing.T) {
	if got := URL("https://paddock.example/releases/paddockd/", "0.1.2"); got != "https://paddock.example/releases/paddockd/0.1.2/paddockd" {
		t.Fatalf("URL = %q", got)
	}
}

func TestTheCurrentReleaseIsUnderTheReleasesURL(t *testing.T) {
	rel := Current("https://paddock.example/releases/paddockd/", "0.1.2")
	if rel.GetVersion() != "0.1.2" || rel.GetUrl() != "https://paddock.example/releases/paddockd/0.1.2/paddockd" {
		t.Fatalf("Current = %v", rel)
	}
	if rel := Current("", ""); rel.GetVersion() != "" || rel.GetUrl() != "" {
		t.Fatalf("Current without a release = %v", rel)
	}
}

func TestMissingReleaseDoesNotStopTheRunningBinary(t *testing.T) {
	path, err := exec.LookPath("cat")
	if err != nil {
		t.Skip(err)
	}
	running, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, n := serve(t, map[string][]byte{"0.2.1": []byte("older release")})
	sb := &hostSandbox{root: t.TempDir()}
	bin := install(t, sb.root, "0.2.4", running)
	cmd := exec.CommandContext(t.Context(), bin)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err = r.Check(t.Context(), sb, "sb")
	in.Close()
	if exit := cmd.Wait(); exit != nil {
		t.Fatalf("the installed process did not exit normally: %v", exit)
	}
	if sandbox.Reason(err) == "" || n.Load() != 1 {
		t.Fatalf("Check = %v after %d downloads, want it refused after one", err, n.Load())
	}
}

func TestFailedDownloadLeavesTheSandboxIntactUntilANewCheck(t *testing.T) {
	const version = "0.2.4-abc+1"
	release := []byte("published")
	for _, c := range []struct {
		name   string
		status int
		failOn int32
	}{
		{"missing on verification", http.StatusNotFound, 1},
		{"missing on repair", http.StatusNotFound, 2},
		{"temporarily unavailable", http.StatusServiceUnavailable, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/private-store/"+version+"/paddockd" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if downloads.Add(1) == c.failOn {
					http.Error(w, "private-response", c.status)
					return
				}
				w.Write(release)
			}))
			t.Cleanup(srv.Close)
			r := New(srv.URL+"/private-store", srv.Client())
			if c.failOn == 2 {
				if _, err := r.hash(t.Context(), version); err != nil {
					t.Fatal(err)
				}
			}
			sb := &hostSandbox{root: t.TempDir()}
			bin := install(t, sb.root, version, []byte("installed"))
			err := r.Check(t.Context(), sb, "sb")
			missing := c.status == http.StatusNotFound
			if err == nil || (sandbox.Reason(err) != "") != missing {
				t.Fatalf("Check on %d = %v, want it refused only on 404", c.status, err)
			}
			if missing {
				for _, want := range []string{version, "404", "restore", URLKey} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
			}
			if strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), srv.URL) {
				t.Fatalf("release server details leaked: %v", err)
			}
			if downloads.Load() != c.failOn || sb.writes != 0 || len(sb.scripts) != 1 || sb.scripts[0] != CheckScript {
				t.Fatalf("%d downloads, %d writes, scripts %q", downloads.Load(), sb.writes, sb.scripts)
			}
			if got, err := os.ReadFile(bin); err != nil || string(got) != "installed" {
				t.Fatalf("installed binary = %q, %v", got, err)
			}
			if v, err := os.Readlink(filepath.Join(sb.root, sandboxlayout.CurrentDir)); err != nil || v != version {
				t.Fatalf("current = %q, %v; want %s", v, err, version)
			}
			if err := r.Check(t.Context(), sb, "sb"); err != nil {
				t.Fatalf("new check after restoration: %v", err)
			}
			if got, err := os.ReadFile(bin); err != nil || !bytes.Equal(got, release) {
				t.Fatalf("binary after repair = %q, %v", got, err)
			}
		})
	}
}
