// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func deployToken(value string) *svcv1.SandboxSecret {
	return &svcv1.SandboxSecret{Name: "DEPLOY_TOKEN", Value: value, Hosts: []*svcv1.SecretHost{
		{Host: "api.example.com", Header: "Authorization", Auth: "bearer"},
		{Host: "git.example.com", Header: "Authorization", Auth: "basic", Username: "x-access-token"},
		{Host: "metrics.example.com", Header: "X-Api-Key", Auth: "raw"},
	}}
}

func wantRules(value string) map[string]map[string]string {
	return map[string]map[string]string{
		"api.example.com":     {"Authorization": "Bearer " + value},
		"git.example.com":     {"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+value))},
		"metrics.example.com": {"X-Api-Key": value},
	}
}

func (e *env) secretsFile() secretenv.Secrets {
	e.t.Helper()
	path := secretenv.Path(e.kit.root(e.record().SandboxID))
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		e.t.Fatalf("%s: %v, %v", path, fi, err)
	}
	got, err := secretenv.Read(path)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) secretVars() map[string]string {
	e.t.Helper()
	return e.secretsFile().Vars()
}

func (e *env) allRules() map[string]map[string]string {
	e.t.Helper()
	return e.kit.e2b.Box(e.record().SandboxID).Rules
}

func (e *env) rules() map[string]map[string]string {
	e.t.Helper()
	out := map[string]map[string]string{}
	for host, headers := range e.allRules() {
		if _, own := credentialHost[host]; !own {
			out[host] = headers
		}
	}
	return out
}

var credentialHost = map[string]bool{"gateway.example.com": true, "runtime.example.com": true, "models.example.com": true}

func TestWakeWritesSecrets(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		secrets := &secretsFake{}
		secrets.set(deployToken("dummy-1"))
		e := newEnvWith(t, k, apiFake{secrets: secrets})
		e.wake(ids.New("evt"))
		want := "dummy-1"
		if k.name == "e2b" {
			want = secretenv.Placeholder("DEPLOY_TOKEN")
		}
		if got := e.secretVars(); !maps.Equal(got, map[string]string{"DEPLOY_TOKEN": want}) {
			t.Fatalf("variables %v", got)
		}
		if k.e2b != nil {
			if got := e.rules(); !equalRules(got, wantRules("dummy-1")) {
				t.Fatalf("rules %v", got)
			}
		}
	})
}

func TestReservedHosts(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnvWith(t, k, apiFake{}, withModels("https://models.example.com"))
		res, err := e.rt.GetReservedHosts(e.ctx, &svcv1.GetReservedHostsRequest{})
		if err != nil || !slices.Equal(res.GetHosts(), []string{"gateway.example.com", "models.example.com"}) {
			t.Fatalf("GetReservedHosts = %v, %v", res, err)
		}
	})
}

func (e *env) setSecrets() {
	e.t.Helper()
	if _, err := e.rt.SetSandboxSecrets(e.ctx, &svcv1.SetSandboxSecretsRequest{AgentId: e.agent}); err != nil {
		e.t.Fatal(err)
	}
}

func TestSecretsChangedWhileAwake(t *testing.T) {
	k := e2bKit(t)
	secrets := &secretsFake{}
	secrets.set(deployToken("dummy-1"))
	e := newEnvWith(t, k, apiFake{secrets: secrets})
	e.wake(ids.New("evt"))
	secrets.set(deployToken("dummy-2"))
	e.setSecrets()
	e.svc.Wait()
	if got := e.rules(); !equalRules(got, wantRules("dummy-2")) {
		t.Fatalf("rules after the change %v", got)
	}
	secrets.set()
	e.setSecrets()
	e.svc.Wait()
	if got := e.rules(); len(got) != 0 {
		t.Fatalf("rules after the binding went away %v", got)
	}
	if got := e.secretVars(); len(got) != 0 {
		t.Fatalf("variables after the binding went away %v", got)
	}
	if r := e.record(); !r.RenewAt.Equal(e.clock.Now().Add(30*time.Minute)) || r.OpID != "" {
		t.Fatalf("record after the change %+v", r)
	}

	e.sleep()
	slept := e.record().RenewAt
	secrets.set(deployToken("dummy-3"))
	e.setSecrets()
	if r := e.record(); !r.RenewAt.Equal(slept) || r.State != lifecycle.Sleeping {
		t.Fatalf("a sleeping record took the change: %+v", r)
	}
	secrets.set(deployToken("dummy-4"))
	e.wake(ids.New("evt"))
	if got := e.rules(); !equalRules(got, wantRules("dummy-4")) {
		t.Fatalf("rules after the wake %v", got)
	}
}

func TestSecretsChangedDuringARenewal(t *testing.T) {
	k := e2bKit(t)
	secrets := &secretsFake{}
	secrets.set(deployToken("dummy-1"))
	e := newEnvWith(t, k, apiFake{secrets: secrets})
	e.wake(ids.New("evt"))
	entered, release := secrets.hold()
	e.setSecrets()
	<-entered
	secrets.set(deployToken("dummy-2"))
	e.setSecrets()
	release()
	e.svc.Wait()
	if got := e.rules(); !equalRules(got, wantRules("dummy-1")) {
		t.Fatalf("rules after the first renewal %v", got)
	}
	if r := e.record(); r.RenewAt.IsZero() || r.RenewAt.After(e.clock.Now()) {
		t.Fatalf("the second change is not due: %+v", r)
	}
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if got := e.rules(); !equalRules(got, wantRules("dummy-2")) {
		t.Fatalf("rules after the second renewal %v", got)
	}
}

func TestSecretsRenewalBacksOff(t *testing.T) {
	k := e2bKit(t)
	secrets := &secretsFake{}
	secrets.set(deployToken("dummy-1"))
	e := newEnvWith(t, k, apiFake{secrets: secrets})
	e.wake(ids.New("evt"))
	secrets.fail(errors.New("the api is down"))
	e.setSecrets()
	e.svc.Wait()
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		r := e.record()
		if r.Failures != i+1 || !r.KeepaliveAt.Equal(e.clock.Now().Add(want)) {
			t.Fatalf("after failure %d: failures %d, tried again at %v, want now+%v", i+1, r.Failures, r.KeepaliveAt, want)
		}
		reads := secrets.count()
		e.clock.Advance(want - time.Second)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if secrets.count() != reads {
			t.Fatalf("renewed before the backoff ran out")
		}
		e.clock.Advance(time.Second)
		if i == 2 {
			secrets.fail(nil)
			secrets.set(deployToken("dummy-2"))
		}
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	r := e.record()
	if r.Failures != 0 || !equalRules(e.rules(), wantRules("dummy-2")) {
		t.Fatalf("after the renewal succeeded: %+v, rules %v", r, e.rules())
	}
}

func TestSecretsChangedDuringAnOperation(t *testing.T) {
	k := e2bKit(t)
	secrets := &secretsFake{}
	secrets.set(deployToken("dummy-1"))
	e := newEnvWith(t, k, apiFake{secrets: secrets})
	e.wake(ids.New("evt"))
	k.failPause.Store(true)
	k.pauseGate = make(chan struct{})
	if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	<-k.paused
	secrets.set(deployToken("dummy-2"))
	e.setSecrets()
	if got := e.rules(); !equalRules(got, wantRules("dummy-1")) {
		t.Fatalf("rules written under another operation's lease %v", got)
	}
	close(k.pauseGate)
	r := e.settle("awake again", inState(lifecycle.Awake))
	if r.RenewAt.After(e.clock.Now()) {
		t.Fatalf("no renewal is due: %+v", r)
	}
	e.svc.Tick(e.ctx)
	r = e.settle("renewed", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake && r.RenewAt.After(e.clock.Now()) })
	if got := e.rules(); !equalRules(got, wantRules("dummy-2")) {
		t.Fatalf("rules after the renewal %v, record %+v", got, r)
	}
}

func equalRules(a, b map[string]map[string]string) bool {
	return maps.EqualFunc(a, b, func(x, y map[string]string) bool { return maps.Equal(x, y) })
}

func TestSecretsAndCredentialsInOneRuleSet(t *testing.T) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	secrets := &secretsFake{}
	secrets.set(deployToken("dummy-1"))
	e := newEnvWith(t, k, apiFake{secrets: secrets}, withModels("https://models.example.com"))
	start := e.clock.Now()
	r := e.wake(ids.New("evt"))
	split := func() (own, bound map[string]map[string]string) {
		own, bound = map[string]map[string]string{}, map[string]map[string]string{}
		for host, headers := range e.allRules() {
			if _, ok := wantRules("")[host]; ok {
				bound[host] = headers
			} else {
				own[host] = headers
			}
		}
		return own, bound
	}
	own, bound := split()
	if len(own) != 2 || !equalRules(bound, wantRules("dummy-1")) {
		t.Fatalf("own %v bound %v", own, bound)
	}
	if !r.RenewAt.Equal(start.Add(30 * time.Minute)) {
		t.Fatalf("renew at %v", r.RenewAt)
	}
	e.clock.Advance(time.Minute)
	secrets.set(deployToken("dummy-2"))
	e.setSecrets()
	e.svc.Wait()
	after, bound := split()
	if len(after) != 2 || !equalRules(bound, wantRules("dummy-2")) {
		t.Fatalf("after the change: own %v bound %v", after, bound)
	}
	if got := e.record(); got.RenewAt.IsZero() || got.RenewAt.After(e.clock.Now().Add(30*time.Minute)) {
		t.Fatalf("renew at after the change %v", got.RenewAt)
	}
	secrets.set(deployToken("dummy-3"))
	e.clock.Advance(30 * time.Minute)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if _, bound := split(); !equalRules(bound, wantRules("dummy-3")) {
		t.Fatalf("the credential renewal dropped or kept stale secrets: %v", bound)
	}
}

func TestEachSecretHandledAsItsMarkSays(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		k.keys = testKeys(t)
		k.provider.InjectFor("gateway.example.com", "api.example.com")
		secrets := &secretsFake{}
		secrets.set(deployToken("dummy-1"))
		e := newEnvWith(t, k, apiFake{secrets: secrets}, withModels("https://models.example.com"))
		r := e.wake(ids.New("evt"))
		got := e.secretsFile()
		if len(got.Credentials) != 2 || got.InFile(signedtoken.AudienceGateway) || !got.InFile(signedtoken.AudienceModels) {
			t.Fatalf("credentials %+v", got.Credentials)
		}
		if v := got.Vars()["DEPLOY_TOKEN"]; v != "dummy-1" {
			t.Fatalf("a secret with headers not injected holds %q, want its value", v)
		}
		if h := got.Secrets[0].Hosts; len(h) != 3 || !h[0].Injected || h[1].Injected || h[2].Injected {
			t.Fatalf("hosts %+v", h)
		}
		for aud, want := range map[string]bool{signedtoken.AudienceGateway: false, signedtoken.AudienceModels: true} {
			path := filepath.Join(sandboxlayout.CredentialsDir, aud)
			b, err := k.readRoot(r.SandboxID, path)
			if want != (err == nil) {
				t.Fatalf("the %s credential's file: %v", aud, err)
			}
			if !want {
				continue
			}
			fi, _ := os.Stat(filepath.Join(k.root(r.SandboxID), path))
			if fi.Mode().Perm() != 0o600 || len(b) == 0 {
				t.Fatalf("the %s credential's file %v, %d bytes", aud, fi.Mode(), len(b))
			}
		}
		sets := k.provider.Sets()
		if len(sets) != 1 || len(sets[0].Credentials) != 2 || len(sets[0].Bound) != 1 || sets[0].Bound[0].Value != "dummy-1" {
			t.Fatalf("handed %+v", sets)
		}
	})
}
