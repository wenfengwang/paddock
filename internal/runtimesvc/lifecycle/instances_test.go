// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

const instanceConfig = `{"apiKey":"k1","image":"t1"}`

func instanceEnv(t *testing.T) (e *env, other *kit, inst *instancesFake) {
	k := e2bKit(t)
	other = e2bKit(t)
	other.e2b.Skip()
	inst = newInstances()
	inst.add("sbp_1", "e2b", instanceConfig)
	e = newEnvWith(t, k, apiFake{instances: inst}, withProvider(instanceConfig, other, "t1"))
	return e, other, inst
}

func (e *env) sandboxesOn(k *kit) []string {
	e.t.Helper()
	list, err := k.provider.List(e.ctx, map[string]string{"paddock_agent_id": e.agent, "paddock_env": "test"})
	if err != nil {
		e.t.Fatal(err)
	}
	return list
}

func paused(k *kit) bool {
	select {
	case <-k.paused:
		return true
	default:
		return false
	}
}

func TestSandboxOnTheAgentsInstance(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	if r := e.wake(ids.New("evt")); r.Provider != deployName || r.ProviderKind != "e2b" {
		t.Fatalf("a sandbox of an agent on the default instance: %+v", r)
	}

	e, other, inst := instanceEnv(t)
	k := e.kit
	inst.name(e.agent, "sbp_1")
	r := e.wake(ids.New("evt"))
	if r.Provider != "sbp_1" || r.ProviderKind != "e2b" {
		t.Fatalf("the record of a sandbox on sbp_1: %+v", r)
	}
	if on := e.sandboxesOn(other); len(on) != 1 || on[0] != r.SandboxID || len(e.sandboxesOn(k)) != 0 {
		t.Fatalf("sandboxes on sbp_1 %v, on builtin %v", on, e.sandboxesOn(k))
	}
	if !strings.Contains(e.logs.String(), `"image":"t1"`) {
		t.Fatalf("the sandbox was not created from the instance's base image: %s", e.logs.String())
	}
	e.sleep()
	if !paused(other) || paused(k) {
		t.Fatal("the sleep did not pause on the record's instance")
	}
	if r = e.wake(ids.New("evt")); r.WakeNumber != 2 || r.Provider != "sbp_1" {
		t.Fatalf("after a wake on sbp_1: %+v", r)
	}

	inst.name(e.agent, deployName)
	e.sleep()
	if !paused(other) || paused(k) {
		t.Fatal("the sleep did not pause on the record's instance")
	}
	e.loseOn(other.provider, r)
	if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}); err != nil {
		t.Fatal(err)
	}
	r = e.settle("recreated", inState(lifecycle.Awake))
	if r.Provider != deployName || r.ProviderKind != "e2b" {
		t.Fatalf("the recreated sandbox's record: %+v", r)
	}
	if on := e.sandboxesOn(k); len(on) != 1 || on[0] != r.SandboxID || len(e.sandboxesOn(other)) != 0 {
		t.Fatalf("sandboxes on builtin %v, on sbp_1 %v", on, e.sandboxesOn(other))
	}
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if on := e.sandboxesOn(k); len(on) != 0 {
		t.Fatalf("sandboxes left on builtin: %v", on)
	}
}

func TestRecordsCheckedAtStart(t *testing.T) {
	e, _, inst := instanceEnv(t)
	inst.name(e.agent, "sbp_1")
	e.wake(ids.New("evt"))
	e.sleep()
	reads := inst.count()
	inst.remove("sbp_1")
	e.redeploy(func(*lifecycle.Options) {})
	if err := e.svc.CheckInstances(e.ctx); err != nil || inst.count() != reads {
		t.Fatalf("a project's missing instance held up the start: %v, %d reads", err, inst.count()-reads)
	}

	b := newEnv(t, e2bKit(t))
	b.wake(ids.New("evt"))
	b.sleep()
	kind := func(kind string) func(*lifecycle.Options) {
		return func(o *lifecycle.Options) { o.Deployment[deployName] = lifecycle.Instance{Kind: kind} }
	}
	b.redeploy(kind("instabox"))
	if err := b.svc.CheckInstances(b.ctx); err == nil || !strings.Contains(err.Error(), "not the record's e2b") {
		t.Fatalf("a record on a deployment instance the file lists with another kind: %v", err)
	}
	b.redeploy(kind("e2b"))
	if err := b.svc.CheckInstances(b.ctx); err != nil {
		t.Fatalf("a record on a deployment instance of its kind: %v", err)
	}
	b.redeploy(func(o *lifecycle.Options) {
		o.Deployment = map[string]lifecycle.Instance{"renamed": o.Deployment[deployName]}
	})
	if err := b.svc.CheckInstances(b.ctx); err == nil || !strings.Contains(err.Error(), `lists no instance "main"`) {
		t.Fatalf("a record on a deployment instance the file no longer lists: %v", err)
	}
	if r := b.record(); r.Lost || r.Provider != deployName || r.SandboxID == "" {
		t.Fatalf("the refused start changed the record: %+v", r)
	}
}

func TestAProviderThatCannotBeOpened(t *testing.T) {
	for name, broken := range map[string]func(f *instancesFake){
		"the api is down":              func(f *instancesFake) { f.fail(status.Error(codes.Unavailable, "the api is down")) },
		"it is gone":                   func(f *instancesFake) { f.remove("sbp_1") },
		"it has another kind":          func(f *instancesFake) { f.add("sbp_1", "instabox", instanceConfig) },
		"its configuration is refused": func(f *instancesFake) { f.add("sbp_1", "e2b", `{"apiKey":"k2"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			e, _, inst := instanceEnv(t)
			inst.name(e.agent, "sbp_1")
			made := e.wake(ids.New("evt")).SandboxID
			e.sleep()
			broken(inst)
			if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
				t.Fatal(err)
			}
			for n := 1; n <= 3; n++ {
				r := e.settle("a wake without its provider", func(r *lifecycle.View) bool { return r.Failures == n })
				if r.State != lifecycle.Sleeping || r.Lost || !r.MissingSince.IsZero() || r.WakeError != "" || r.SandboxID != made {
					t.Fatalf("after %d wakes: %+v", n, r)
				}
				e.clock.Advance(r.RetryAt.Sub(e.clock.Now()) + time.Second)
				if n == 3 {
					inst.fail(nil)
					inst.add("sbp_1", "e2b", instanceConfig)
				}
				e.svc.Tick(e.ctx)
			}
			if r := e.settle("a wake with its provider again", inState(lifecycle.Awake)); r.SandboxID != made {
				t.Fatalf("the agent has another sandbox: %+v", r)
			}
			if !strings.Contains(e.logs.String(), `"alert":true`) {
				t.Fatalf("nobody was told: %s", e.logs.String())
			}
		})
	}
}

func TestSandboxIDNamesOneRecord(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	r := e.wake(ids.New("evt"))
	other := ids.New("agt")
	_, err := e.pool.Exec(e.ctx, `INSERT INTO runtime_sandboxes (agent_id, record) VALUES ($1, jsonb_build_object('sandboxId', $2::text, 'provider', 'sbp_1', 'kind', 'e2b'))`, other, r.SandboxID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("a second record with sandbox %s: %v", r.SandboxID, err)
	}
	for _, id := range []string{other, ids.New("agt")} {
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO runtime_sandboxes (agent_id, record) VALUES ($1, '{}')`, id); err != nil {
			t.Fatalf("a record without a sandbox: %v", err)
		}
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE runtime_sandboxes SET record = record || jsonb_build_object('sandboxId', $2::text) WHERE agent_id = $1`, other, r.SandboxID); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("a record taking sandbox %s: %v", r.SandboxID, err)
	}
	if got := e.record(); got.SandboxID != r.SandboxID {
		t.Fatalf("the first agent's record: %+v", got)
	}
}

func TestDeploymentInstancesByName(t *testing.T) {
	k, second := e2bKit(t), e2bKit(t)
	inst := newInstances()
	e := newEnvWith(t, k, apiFake{instances: inst}, func(o *lifecycle.Options) {
		o.Deployment["second"] = lifecycle.Instance{Kind: "e2b", Config: instanceConfig}
	}, withProvider(instanceConfig, second, "t2"))
	inst.name(e.agent, "second")
	r := e.wake(ids.New("evt"))
	if r.Provider != "second" || r.ProviderKind != "e2b" {
		t.Fatalf("the record of a sandbox on the second deployment instance: %+v", r)
	}
	if on := e.sandboxesOn(second); len(on) != 1 || on[0] != r.SandboxID || len(e.sandboxesOn(k)) != 0 {
		t.Fatalf("sandboxes on second %v, on the default %v", on, e.sandboxesOn(k))
	}
	if !strings.Contains(e.logs.String(), `"image":"t2"`) {
		t.Fatalf("the sandbox was not created from the second instance's base image: %s", e.logs.String())
	}
	e.sleep()
	if !paused(second) || paused(k) {
		t.Fatal("the sleep did not pause on the record's deployment instance")
	}
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatalf("a record on a listed deployment instance: %v", err)
	}
}

func TestNoDeploymentInstance(t *testing.T) {
	e := newEnvWith(t, e2bKit(t), apiFake{}, func(o *lifecycle.Options) { o.Deployment = nil })
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatalf("the start without deployment instances: %v", err)
	}
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	r := e.settle("a wake without an instance", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if r.SandboxID != "" || r.State != lifecycle.Sleeping || r.Lost {
		t.Fatalf("a wake without an instance: %+v", r)
	}
	if !strings.Contains(e.logs.String(), `sandbox.providers lists no instance \"main\"`) {
		t.Fatalf("the failure does not name the unlisted instance: %s", e.logs.String())
	}
}
