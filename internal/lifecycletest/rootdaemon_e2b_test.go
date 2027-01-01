// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package lifecycletest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const fakeDaemonEnvScript = `printf 'PADDOCK_AGENT_ID=agt_e2btest\nPADDOCK_GATEWAY_ADDR=127.0.0.1:1\n' >/etc/paddock/daemon.env`

const tamperScript = `printf '#!/bin/sh\nexit 0\n' >` + devPaddockd + `.t && chmod 755 ` + devPaddockd + `.t && mv -f ` + devPaddockd + `.t ` + devPaddockd

func TestRootDaemonOnE2B(t *testing.T) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("E2B_API_KEY not set")
	}
	release, err := os.ReadFile(buildPaddockd(t, "linux", "amd64"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(release)
	want := hex.EncodeToString(sum[:])

	ctx := context.Background()
	p := e2b.NewProvider(key, "e2b.app", http.DefaultClient, serveRelease(t, release))
	md := map[string]string{"paddock_agent_id": fmt.Sprintf("agt_e2btest_root_%d", time.Now().Unix()), "paddock_env": "e2btest"}
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: "base", Metadata: md})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { p.Kill(context.WithoutCancel(ctx), id) })
	as := func(user, script string) (sandbox.RunResult, error) {
		return p.RunRoot(ctx, id, "runuser -u "+user+" -- /bin/bash -c '"+strings.ReplaceAll(script, "'", `'\''`)+"'")
	}
	run := func(user, script string) string {
		t.Helper()
		res, err := as(user, script)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s as %s: %+v, %v", script, user, res, err)
		}
		return strings.TrimSpace(res.Stdout)
	}
	if err := installPaddockd(ctx, p, id, release); err != nil {
		t.Fatal(err)
	}
	run("root", fakeDaemonEnvScript)
	run("root", tamperScript)

	supervise := func(wake int64, restart bool) (sandbox.RunResult, error) {
		return p.RunRoot(ctx, id, daemonrelease.SuperviseScript(sandbox.ScriptRoot+sandboxlayout.CurrentBinary, wake, "", restart))
	}
	if err := p.Releases.Check(ctx, p, id); err != nil {
		t.Fatalf("the release check: %v", err)
	}
	res, err := supervise(1, false)
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "wake=0") {
		t.Fatalf("supervise = %+v, %v", res, err)
	}
	if got := run("root", "sha256sum "+devPaddockd+" | cut -d ' ' -f 1"); got != want {
		t.Fatalf("paddockd sha256 %s after the wake, want the release's", got)
	}

	processes := func() (supervisor, daemon, sandboxService string) {
		return run("user", "pgrep -u root -fx '/opt/paddock/bin/current/paddockd supervise.*' || true"),
			run("user", "pgrep -u root -fx /opt/paddock/bin/current/paddockd || true"),
			run("user", "pgrep -u user -x paddockd || true")
	}
	waitFor := func(what string, ok func(s, d, sb string) bool) (string, string, string) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			s, d, sb := processes()
			if ok(s, d, sb) {
				return s, d, sb
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: supervisor %q, daemon %q, sandbox service %q\n%s", what, s, d, sb,
					run("root", "ps -eo user,pid,args | grep [p]addockd; tail -n 20 /var/lib/paddock/log/*.log; true"))
			}
			time.Sleep(time.Second)
		}
	}
	running := func(s, d, sb string) bool { return s != "" && d != "" && sb != "" }
	supervisor, _, sandboxService := waitFor("after the wake", running)

	for _, path := range []string{"/opt/paddock/bin/current/paddockd", "/var/lib/paddock/run/x", "/etc/paddock/runtime-keys"} {
		if res, err := as("user", "echo x >>"+path); err != nil || res.ExitCode == 0 {
			t.Fatalf("the user wrote %s: %+v, %v", path, res, err)
		}
	}

	run("user", "pkill -x paddockd; sleep 3; true")
	s, _, _ := waitFor("after pkill as user", func(s, d, sb string) bool { return running(s, d, sb) && sb != sandboxService })
	if s != supervisor {
		t.Fatalf("the supervisor is %q after pkill as user, was %q", s, supervisor)
	}

	run("root", tamperScript+" && pkill -KILL -fx /opt/paddock/bin/current/paddockd; true")
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Check(ctx, id); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res, err := supervise(2, false); err != nil || res.ExitCode != 0 {
		t.Fatalf("supervise after a pause = %+v, %v", res, err)
	}
	if got := run("root", "sha256sum "+devPaddockd+" | cut -d ' ' -f 1"); got != want {
		t.Fatalf("paddockd sha256 %s after the next wake, want the release's", got)
	}
	s, d, _ := waitFor("after the next wake", running)
	if s == supervisor {
		t.Fatalf("the supervisor %s that ran the changed binary still runs", s)
	}
	for _, pid := range append(strings.Fields(s), strings.Fields(d)...) {
		if got := run("root", "sha256sum /proc/"+pid+"/exe | cut -d ' ' -f 1"); got != want {
			t.Fatalf("process %s runs a binary with sha256 %s, want the release's", pid, got)
		}
	}

	if res, err := supervise(3, true); err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "wake=2") {
		t.Fatalf("supervise with a restart = %+v, %v", res, err)
	}
	s2, _, _ := waitFor("after the restart", func(s2, d2, sb string) bool { return running(s2, d2, sb) && d2 != d })
	if s2 != s {
		t.Fatalf("the supervisor is %q after the restart, was %q", s2, s)
	}
}
