// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func testKeys(t *testing.T) signedtoken.Keys {
	t.Helper()
	enc, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := signedtoken.ParseKeys(enc)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var audiences = map[string]string{
	"gateway.example.com": signedtoken.AudienceGateway,
	"models.example.com":  signedtoken.AudienceModels,
}

// rules checks the box's egress rules: one per host of paddock's own
// services, each with a credential of that host's audience that expires its
// audience's lifetime after now. It returns the credentials by audience.
func rules(t *testing.T, e *env, id string, now time.Time) map[string]string {
	t.Helper()
	return rulesFor(t, e, id, now, audiences)
}

func rulesFor(t *testing.T, e *env, id string, now time.Time, audiences map[string]string) map[string]string {
	t.Helper()
	got := e.kit.e2b.Box(id).Rules
	if len(got) != len(audiences) {
		t.Fatalf("rules %v", got)
	}
	creds := map[string]string{}
	for _, host := range slices.Sorted(maps.Keys(audiences)) {
		aud, h := audiences[host], got[host]
		cred, ok := strings.CutPrefix(h["Authorization"], "Bearer ")
		if len(h) != 1 || !ok {
			t.Fatalf("the rule of %s sets %d headers", host, len(h))
		}
		c, err := e.kit.keys.Verify(cred, aud, now)
		if err != nil || c.Subject != e.agent || c.Project != "prj_1" || c.IssuedAt != now.Unix() || c.ExpiresAt != now.Add(signedtoken.Lifetime(aud)).Unix() {
			t.Fatalf("the credential for %s: %+v, %v", host, c, err)
		}
		creds[aud] = cred
	}
	return creds
}

func noCredentialIn(t *testing.T, e *env, id string, creds map[string]string) {
	t.Helper()
	box := e.kit.e2b.Box(id)
	if _, ok := box.Files[sandboxlayout.RuntimeKeys]; !ok {
		t.Fatalf("no runtime keys in the sandbox: %v", box.Files)
	}
	for path, content := range box.Files {
		if strings.HasPrefix(path, sandboxlayout.CredentialsDir) {
			t.Fatalf("the sandbox holds %s", path)
		}
		for _, c := range creds {
			if strings.Contains(string(content), c) {
				t.Fatalf("%s holds a credential", path)
			}
		}
	}
}

func TestE2BCredentialsOnlyInEgressRules(t *testing.T) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	e := newEnvWith(t, k, apiFake{}, withModels("https://models.example.com"))
	start := e.clock.Now()
	r := e.wake(ids.New("evt"))
	first := rules(t, e, r.SandboxID, start)
	noCredentialIn(t, e, r.SandboxID, first)
	if _, err := e.kit.keys.Verify(first[signedtoken.AudienceModels], signedtoken.AudienceModels, start.Add(24*time.Hour-time.Second)); err != nil {
		t.Fatalf("the model credential before 24 h: %v", err)
	}
	if _, err := e.kit.keys.Verify(first[signedtoken.AudienceGateway], signedtoken.AudienceGateway, start.Add(time.Hour)); err == nil {
		t.Fatal("the gateway credential outlived an hour")
	}
	if !r.RenewAt.Equal(start.Add(30 * time.Minute)) {
		t.Fatalf("renew at %v", r.RenewAt)
	}

	e.clock.Advance(29 * time.Minute)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if again := rules(t, e, r.SandboxID, start); !maps.Equal(again, first) {
		t.Fatal("the credentials were issued again before they were due")
	}
	e.clock.Advance(time.Minute)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	renewed := rules(t, e, r.SandboxID, e.clock.Now())
	for aud, cred := range renewed {
		if cred == first[aud] {
			t.Fatalf("the %s credential was not issued again", aud)
		}
	}
	if got := e.record(); got.State != lifecycle.Awake || !got.RenewAt.Equal(e.clock.Now().Add(30*time.Minute)) {
		t.Fatalf("after the renewal: %+v", got)
	}
	noCredentialIn(t, e, r.SandboxID, renewed)

	e.sleep()
	e.clock.Advance(5 * time.Hour)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if got := e.record(); got.State != lifecycle.Sleeping {
		t.Fatalf("a sleeping sandbox after its renewal was due: %+v", got)
	}
	woke := e.wake(ids.New("evt"))
	again := rules(t, e, woke.SandboxID, e.clock.Now())
	for aud, cred := range again {
		if cred == renewed[aud] {
			t.Fatalf("the wake issued no new %s credential", aud)
		}
	}
	noCredentialIn(t, e, woke.SandboxID, again)
}

func TestE2BHostSetStaysUntilTheNextWake(t *testing.T) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	e := newEnvWith(t, k, apiFake{}, withModels("https://models.example.com"))
	moved := map[string]string{
		"gateway2.example.com": signedtoken.AudienceGateway,
		"models2.example.com":  signedtoken.AudienceModels,
	}
	hostSet := func(id string, hosts map[string]string, gateway, models string) {
		t.Helper()
		rulesFor(t, e, id, e.clock.Now(), hosts)
		b, err := e.kit.readRoot(id, sandboxlayout.DaemonEnv)
		if err != nil || !strings.Contains(string(b), "PADDOCK_GATEWAY_ADDR="+gateway+":443\n") {
			t.Fatalf("the daemon environment %s, %v; want the gateway %s", b, err, gateway)
		}
		got, err := e.rt.GetSandboxWelcome(e.ctx, &svcv1.GetSandboxWelcomeRequest{AgentId: e.agent})
		if err != nil || got.GetModelBaseUrl() != models {
			t.Fatalf("the model base URL %v, %v; want %s", got, err, models)
		}
	}
	r := e.wake(ids.New("evt"))
	hostSet(r.SandboxID, audiences, "gateway.example.com", "https://models.example.com")

	e.redeploy(func(o *lifecycle.Options) {
		o.DaemonGatewayAddr, o.ModelEndpoint = "gateway2.example.com:443", "https://models2.example.com"
	})
	hostSet(r.SandboxID, audiences, "gateway.example.com", "https://models.example.com")
	e.clock.Advance(30 * time.Minute)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if got := e.record(); got.State != lifecycle.Awake || !got.RenewAt.Equal(e.clock.Now().Add(30*time.Minute)) {
		t.Fatalf("after the renewal: %+v", got)
	}
	hostSet(r.SandboxID, audiences, "gateway.example.com", "https://models.example.com")
	if n := k.restarts.Load(); n != 0 {
		t.Fatalf("%d daemon restarts while awake", n)
	}

	e.sleep()
	k.setFailEnsure(true)
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	failed := e.settle("the failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if !failed.RestartDaemon || failed.Hosts.ModelEndpoint != "https://models2.example.com" {
		t.Fatalf("the failed wake's record: %+v", failed)
	}
	k.setFailEnsure(false)
	e.clock.Advance(61 * time.Second)
	e.svc.Tick(e.ctx)
	woke := e.settle("the retried wake", inState(lifecycle.Awake))
	hostSet(woke.SandboxID, moved, "gateway2.example.com", "https://models2.example.com")
	if n := k.restarts.Load(); n != 1 || woke.RestartDaemon {
		t.Fatalf("%d daemon restarts at the wake to the new host set, record %+v", n, woke)
	}

	e.sleep()
	e.wake(ids.New("evt"))
	if n := k.restarts.Load(); n != 1 {
		t.Fatalf("%d daemon restarts after a wake with the same host set", n)
	}
}

func TestRetriedFreshWakeDoesNotRestartTheDaemon(t *testing.T) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	e := newEnvWith(t, k, apiFake{}, withModels("https://models.example.com"))
	e.gw.failIdle(errors.New("the gateway is restarting"))
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	failed := e.settle("the failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if failed.SandboxID == "" || failed.RestartDaemon || failed.Hosts.ModelEndpoint != "https://models.example.com" {
		t.Fatalf("the failed fresh wake's record: %+v", failed)
	}
	e.gw.failIdle(nil)
	e.clock.Advance(61 * time.Second)
	e.svc.Tick(e.ctx)
	woke := e.settle("the retried wake", inState(lifecycle.Awake))
	if woke.SandboxID != failed.SandboxID {
		t.Fatalf("the retry created another sandbox: %s, was %s", woke.SandboxID, failed.SandboxID)
	}
	if n := k.restarts.Load(); n != 0 {
		t.Fatalf("%d daemon restarts at the retry of a fresh wake", n)
	}
	if woke.Resumes != failed.Resumes+1 {
		t.Fatalf("the daemon of the failed wake keeps its connections: %d resumes, then %d", failed.Resumes, woke.Resumes)
	}
}

func TestE2BRulesNeedAHostPerAudience(t *testing.T) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	e := newEnvWith(t, k, apiFake{}, withModels("https://gateway.example.com"))
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	r := e.settle("the failed wake", func(r *lifecycle.View) bool { return r.Failures > 0 })
	if r.State == lifecycle.Awake || !strings.Contains(e.logs.String(), "share the host gateway.example.com") {
		t.Fatalf("record %+v, logs %s", r, e.logs.String())
	}
}

func TestCredentialFilesExpireAndRenewWhileAwake(t *testing.T) {
	for name, mk := range map[string]func(t *testing.T) *kit{"instabox": instaboxKit, "local": localKit} {
		t.Run(name, func(t *testing.T) {
			k := mk(t)
			k.keys = testKeys(t)
			e := newEnv(t, k)
			start := e.clock.Now()
			r := e.wake(ids.New("evt"))
			read := func(id string, at time.Time) map[string]string {
				t.Helper()
				out := map[string]string{}
				for _, aud := range []string{signedtoken.AudienceGateway, signedtoken.AudienceModels} {
					b, err := e.kit.readRoot(id, sandboxlayout.CredentialsDir+aud)
					if err != nil {
						t.Fatalf("the %s credential: %v", aud, err)
					}
					c, err := k.keys.Verify(string(b), aud, at)
					if err != nil || c.Subject != e.agent || c.ExpiresAt != at.Add(signedtoken.Lifetime(aud)).Unix() {
						t.Fatalf("the %s credential: %+v, %v", aud, c, err)
					}
					out[aud] = string(b)
				}
				return out
			}
			first := read(r.SandboxID, start)
			if !r.RenewAt.Equal(start.Add(30 * time.Minute)) {
				t.Fatalf("renew at %v", r.RenewAt)
			}
			e.clock.Advance(30 * time.Minute)
			e.svc.Tick(e.ctx)
			e.svc.Wait()
			renewed := read(r.SandboxID, e.clock.Now())
			for aud, cred := range renewed {
				if cred == first[aud] {
					t.Fatalf("the %s credential was not issued again", aud)
				}
			}
			if got := e.record(); got.State != lifecycle.Awake || !got.RenewAt.Equal(e.clock.Now().Add(30*time.Minute)) {
				t.Fatalf("after the renewal: %+v", got)
			}
		})
	}
}

func TestCAVariablesOnlyWithEgressRules(t *testing.T) {
	withBundle := func(t *testing.T) *kit {
		k := e2bKit(t)
		k.e2b.Image = map[string]string{e2b.SystemCABundle: "certificates"}
		return k
	}
	for _, c := range []struct {
		name string
		mk   func(t *testing.T) *kit
		want bool
	}{
		{"e2b", withBundle, true},
		{"e2b without the bundle", e2bKit, false},
		{"instabox", instaboxKit, false},
		{"local", localKit, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := c.mk(t)
			k.keys = testKeys(t)
			e := newEnvWith(t, k, apiFake{}, withModels("https://models.example.com"))
			r := e.wake(ids.New("evt"))
			b, err := e.kit.readRoot(r.SandboxID, sandboxlayout.DaemonEnv)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range sandboxlayout.CAVariables {
				if got := strings.Contains(string(b), v+"="+e2b.SystemCABundle+"\n"); got != c.want {
					t.Errorf("the daemon environment has %s: %v, want %v\n%s", v, got, c.want, b)
				}
			}
			if !strings.Contains(string(b), "PADDOCK_AGENT_ID="+e.agent+"\n") {
				t.Errorf("the daemon environment lacks the agent:\n%s", b)
			}
		})
	}
}
