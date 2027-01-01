// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package lifecycletest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type secretsLog struct {
	mu   sync.Mutex
	last sandbox.Secrets
}

func (l *secretsLog) get() sandbox.Secrets {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

func (l *secretsLog) header(host string) string {
	for _, b := range l.get().Bound {
		for _, h := range b.Headers {
			if h.Host == host {
				return h.HeaderValue
			}
		}
	}
	return ""
}

type recordingSecrets struct {
	withPaddockd
	log *secretsLog
}

func (p recordingSecrets) Inject(ctx context.Context, id string, s sandbox.Secrets) (sandbox.Secrets, error) {
	out, err := p.withPaddockd.Inject(ctx, id, s)
	if err == nil {
		p.log.mu.Lock()
		defer p.log.mu.Unlock()
		p.log.last = s
	}
	return out, err
}

func TestHostBoundSecretsOnE2B(t *testing.T) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("E2B_API_KEY not set")
	}
	bin := buildPaddockd(t, "linux", "amd64")
	release, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	log := &secretsLog{}
	p := recordingSecrets{withPaddockd{Provider: e2b.NewProvider(key, "e2b.app", http.DefaultClient, serveRelease(t, release)), bin: bin}, log}
	stamp := fmt.Sprint(time.Now().UnixNano())
	first, second := "dummybound"+stamp+"a", "dummybound"+stamp+"b"
	token := func(v string) *svcv1.SandboxSecret {
		return &svcv1.SandboxSecret{Name: "DEPLOY_TOKEN", Value: v, Hosts: []*svcv1.SecretHost{{Host: "httpbin.org", Header: "Authorization", Auth: "bearer"}}}
	}
	secrets := &secretsFake{}
	secrets.set(token(first))
	s := newStack(t, p, true, apiFake{secrets: secrets}, 3*time.Minute)
	sandboxID := func() string {
		r, err := s.rt.Record(s.ctx, s.agent)
		if err != nil || r == nil {
			t.Fatalf("record %v, %v", r, err)
		}
		return r.SandboxID
	}
	root := func(script string) string {
		t.Helper()
		res, err := p.RunRoot(s.ctx, sandboxID(), script)
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		return res.Stdout + res.Stderr
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the sandbox's state:\n%s", root(diagnoseScript))
		}
	})
	headers := func() string {
		t.Helper()
		return s.exec("sh", "-c", `curl -s -m 20 -H "Authorization: Bearer $DEPLOY_TOKEN" https://httpbin.org/headers`).Stdout
	}

	placeholder := secretenv.Placeholder("DEPLOY_TOKEN")
	if got := strings.TrimSpace(s.exec("sh", "-c", "echo $DEPLOY_TOKEN").Stdout); got != placeholder {
		t.Fatalf("DEPLOY_TOKEN in a command is %q, want the placeholder", got)
	}
	s.settle(rtlifecycle.Awake)
	if got := headers(); !strings.Contains(got, "Bearer "+first) || strings.Contains(got, placeholder) {
		t.Fatalf("the bound host did not get the value: %s", got)
	}
	var hosts []string
	for _, c := range log.get().Credentials {
		hosts = append(hosts, c.Host)
	}
	if !slices.Equal(hosts, []string{"gateway.example.com", "models.example.com"}) {
		t.Fatalf("the credentials are for %v", hosts)
	}
	if log.header("httpbin.org") != "Bearer "+first {
		t.Fatalf("the secrets lack the bound header of httpbin.org: %+v", log.get().Bound)
	}
	var written secretenv.Secrets
	if err := json.Unmarshal([]byte(root("cat "+sandbox.SecretsPath)), &written); err != nil {
		t.Fatal(err)
	}
	for _, c := range written.Credentials {
		if !c.Injected {
			t.Fatalf("%s: the credential of %s is not marked injected", sandbox.SecretsPath, c.Audience)
		}
	}
	for _, sec := range written.Secrets {
		if sec.Value != secretenv.Placeholder(sec.Name) {
			t.Fatalf("%s: %s holds %q, want its placeholder", sandbox.SecretsPath, sec.Name, sec.Value)
		}
		for _, h := range sec.Hosts {
			if !h.Injected {
				t.Fatalf("%s: the header of %s for %s is not marked injected", sandbox.SecretsPath, sec.Name, h.Host)
			}
		}
	}
	pattern := "dummyboun[d]" + stamp
	if got := root(`grep -rlaE '` + pattern + `' /etc /home /root /tmp /run /opt /var 2>/dev/null; for p in /proc/[0-9]*; do grep -qaE '` + pattern + `' $p/environ $p/cmdline 2>/dev/null && echo $p; done; true`); strings.TrimSpace(got) != "" {
		t.Fatalf("the sandbox holds the value: %s", got)
	}

	secrets.set(token(second))
	if _, err := s.runtime.SetSandboxSecrets(s.ctx, &svcv1.SetSandboxSecretsRequest{AgentId: s.agent}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); log.header("httpbin.org") != "Bearer "+second; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the change was not written: %+v", log.get().Bound)
		}
	}
	if got := headers(); !strings.Contains(got, "Bearer "+second) {
		t.Fatalf("a value changed while awake did not reach a new connection: %s", got)
	}

	s.sleep()
	s.settle(rtlifecycle.Sleeping)
	secrets.set(token(first))
	if _, err := s.runtime.SetSandboxSecrets(s.ctx, &svcv1.SetSandboxSecretsRequest{AgentId: s.agent}); err != nil {
		t.Fatal(err)
	}
	if got := headers(); !strings.Contains(got, "Bearer "+first) {
		t.Fatalf("the rules after the wake: %s", got)
	}
	if got := strings.TrimSpace(s.exec("sh", "-c", "echo $DEPLOY_TOKEN").Stdout); got != placeholder {
		t.Fatalf("DEPLOY_TOKEN after the wake is %q", got)
	}
}
