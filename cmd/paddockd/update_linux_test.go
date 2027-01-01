// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	"github.com/wenfengwang/paddock/internal/proctree"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

// TestAnUpdateMovesBothProcesses: at the gateway's word paddockd starts again on the release that it has fetched. The sandbox
// service does so as well, once the last command and the last terminal in it have ended.
func TestAnUpdateMovesBothProcesses(t *testing.T) {
	gw := fakegateway.New(t, "agt_run")
	gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gw.Serve(ln)
	releases := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(buildRelease(t, "9.9.0")))))
	defer releases.Close()
	gw.SetDaemonReleaseAt("9.9.0", releases.URL+"/paddockd")

	bin, socket := build(t), filepath.Join(t.TempDir(), "service")
	paths, supervise := supervised(t, bin, "PADDOCK_AGENT_ID=agt_run", "PADDOCK_GATEWAY_ADDR="+ln.Addr().String(), daemon.ToolAddrEnv+"=127.0.0.1:0", sandboxlayout.ServiceAddrEnv+"=unix://"+socket)
	install(t, paths, bin)
	keys, err := signedtoken.ParseKeys("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(paths.RuntimeKeys()), 0o755), os.WriteFile(paths.RuntimeKeys(), []byte(keys.PublicKeys()), 0o644)); err != nil {
		t.Fatal(err)
	}
	supervise("--wake=1")
	gw.Wait(func() bool { return gw.Fetched() == "9.9.0" })

	cc, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	credential, err := keys.Issue(signedtoken.AudienceSandbox, "agt_run", "", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	service := func() (pid int, release string) { return sandboxService(paths) }
	gw.Wait(func() bool { _, release := service(); return release == "9.8.7" })
	gw.Wait(func() bool { gw.Update(); return len(gw.Hellos()) == 2 }) // it stays until it has its first version
	if h := gw.Hellos()[1]; h.GetStart() != linkv1.Start_START_UPDATE || h.GetPreviousVersion() != "9.8.7" || h.GetDaemonVersion() != "9.9.0" {
		t.Fatalf("the daemon came back with %v", h)
	}
	gw.Wait(func() bool { _, release := service(); return release == "9.9.0" })

	// The next one finds the service at work. The daemon stays for that, so the supervisor's signal comes from here.
	sandbox, ctx := svcv1.NewRuntimeClient(cc), metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+credential)
	work := t.TempDir()
	command, err := sandbox.Exec(ctx, &svcv1.ExecRequest{Command: []string{"sh", "-c", "setsid sleep 300 > /dev/null 2>&1 & echo $! > " + work + "/left"}}, grpc.WaitForReady(true))
	for err == nil {
		_, err = command.Recv()
	}
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if _, err := sandbox.OpenPty(ctx, &svcv1.OpenPtyRequest{Id: "t1", Command: []string{"sh", "-c", "until [ -e " + work + "/end ]; do sleep 0.02; done"}}); err != nil {
		t.Fatal(err)
	}
	busy, _ := service()
	if err := syscall.Kill(busy, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if pid, _ := service(); pid != busy {
		t.Fatal("the sandbox service ended although a terminal ran in it")
	}
	if err := os.WriteFile(work+"/end", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gw.Wait(func() bool { pid, release := service(); return pid != busy && release == "9.9.0" })
	if _, err := sandbox.ListPtys(ctx, &svcv1.ListPtysRequest{}, grpc.WaitForReady(true)); err != nil {
		t.Errorf("the sandbox service that comes next: %v", err)
	}
	background, _ := os.ReadFile(work + "/left")
	if sleeps, _ := strconv.Atoi(strings.TrimSpace(string(background))); sleeps == 0 || syscall.Kill(sleeps, syscall.SIGKILL) != nil {
		t.Errorf("process %q, which a command had left in the background, ended with the sandbox service", background)
	}
	if len(gw.Hellos()) != 2 {
		t.Errorf("%d daemons, want one for each release", len(gw.Hellos()))
	}
}

func install(t *testing.T, paths daemon.Paths, bin string) {
	t.Helper()
	first := filepath.Join(paths.BinDir(), "9.8.7")
	if err := errors.Join(os.MkdirAll(first, 0o755), os.Link(bin, filepath.Join(first, "paddockd")), os.Symlink("9.8.7", filepath.Dir(paths.CurrentBinary()))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			for _, name := range []string{paths.DaemonLogFile(), paths.SandboxLogFile(), paths.SupervisorOutputFile()} {
				log, err := os.ReadFile(name)
				t.Logf("%s: %v\n%s", name, err, log)
			}
		}
	})
}

func sandboxService(paths daemon.Paths) (pid int, release string) {
	pid, _ = proctree.Holder(filepath.Join(paths.Root, sandboxlayout.SandboxLock))
	exe, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	return pid, filepath.Base(filepath.Dir(exe))
}

func speaking(t *testing.T, protocol int) string {
	t.Helper()
	file, err := filepath.Abs("../../internal/daemon/link/link.go")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(file)
	own := regexp.MustCompile(`(\bProtocolVersion\s+= )` + strconv.Itoa(fakegateway.Protocol) + `\b`)
	if err != nil || !own.Match(source) {
		t.Fatalf("no protocol version in %s: %v", file, err)
	}
	changed, overlay := filepath.Join(t.TempDir(), "link.go"), filepath.Join(t.TempDir(), "overlay.json")
	replace, err := json.Marshal(map[string]any{"Replace": map[string]string{file: changed}})
	if err := errors.Join(err, os.WriteFile(changed, own.ReplaceAll(source, []byte("${1}"+strconv.Itoa(protocol))), 0o644), os.WriteFile(overlay, replace, 0o644)); err != nil {
		t.Fatal(err)
	}
	return "-overlay=" + overlay
}

func TestARefusedDaemon(t *testing.T) {
	const next = fakegateway.Protocol + 1
	bin := build(t)
	program, err := os.ReadFile(buildRelease(t, "9.9.0", speaking(t, next)))
	if err != nil {
		t.Fatal(err)
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	half := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(program)))
		w.Write(program[:len(program)/2])
	}
	const firstBoot = linkv1.Start_START_FIRST_BOOT
	for _, c := range []struct {
		name     string
		release  string
		welcomed bool
		failures []http.HandlerFunc
		start    linkv1.Start
		previous string
	}{
		{name: "at its start", release: "9.9.0", start: firstBoot},
		{name: "after a Welcome", release: "9.9.0", welcomed: true, start: linkv1.Start_START_UPDATE, previous: "9.8.7"},
		{name: "published late", release: "9.9.0", failures: []http.HandlerFunc{status(404), status(500)}, start: firstBoot},
		{name: "cut off", release: "9.9.0", failures: []http.HandlerFunc{half}, start: firstBoot},
		{name: "its own release", release: "9.8.7"},
		{name: "no release"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var downloads atomic.Int32
			releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n := int(downloads.Add(1)); n <= len(c.failures) {
					c.failures[n-1](w, r)
					return
				}
				w.Write(program)
			}))
			defer releases.Close()
			gw := fakegateway.New(t, "agt_run")
			gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			gw.Serve(ln)
			paths, supervise := supervised(t, bin, "PADDOCK_AGENT_ID=agt_run", "PADDOCK_GATEWAY_ADDR="+ln.Addr().String(), daemon.ToolAddrEnv+"=127.0.0.1:0")
			install(t, paths, bin)
			if c.welcomed {
				supervise()
				gw.Wait(gw.Connected)
			}
			gw.SetDaemonReleaseAt(c.release, releases.URL)
			gw.SetProtocol(next)
			if c.welcomed {
				gw.Disconnect()
				gw.Wait(func() bool { return !gw.Connected() })
			} else {
				supervise()
			}
			if c.start == linkv1.Start_START_UNSPECIFIED {
				gw.Wait(func() bool { return len(gw.Hellos()) == 5 })
				gw.SetProtocol(fakegateway.Protocol)
				gw.Wait(gw.Connected)
				for _, h := range gw.Hellos() {
					if h.GetInstanceId() != gw.Hellos()[0].GetInstanceId() || downloads.Load() != 0 {
						t.Fatalf("after %d downloads the gateway takes %v", downloads.Load(), h)
					}
				}
				return
			}
			gw.Wait(gw.Connected)
			hellos := gw.Hellos()
			if h := hellos[len(hellos)-1]; h.GetDaemonVersion() != "9.9.0" || h.GetStart() != c.start || h.GetPreviousVersion() != c.previous {
				t.Errorf("paddockd came back with %v", h)
			}
			if n := int(downloads.Load()); n != len(c.failures)+1 {
				t.Errorf("the release was fetched %d times", n)
			}
			gw.Wait(func() bool { _, release := sandboxService(paths); return release == "9.9.0" })
		})
	}
}
