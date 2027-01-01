// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"crypto/ed25519"
	"encoding/pem"
	"strings"
	"sync"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

func (e *env) sshKeys() (privateKey, hostKey string) {
	e.t.Helper()
	_, priv := sshtest.NewKey(e.t)
	return string(priv), e.vendors.SSH.AuthorizedHostKey()
}

func (e *env) newHostKey() string {
	e.t.Helper()
	k, _ := sshtest.NewKey(e.t)
	e.vendors.SSH.SetHostKey(k)
	return e.vendors.SSH.AuthorizedHostKey()
}

func (e *env) createSSH() string {
	e.t.Helper()
	priv, host := e.sshKeys()
	return e.createSandboxProvider("", e.project, map[string]any{"kind": "ssh",
		"config": map[string]any{"host": "machine.example.com", "user": "paddock", "privateKey": priv, "hostKey": host}})["id"].(string)
}

func (e *env) agentOn(provider string) result {
	e.t.Helper()
	return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
		body: map[string]any{"sandboxProvider": provider}})
}

func (e *env) moveAgent(agentID, provider string) result {
	e.t.Helper()
	return e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, body: map[string]any{"sandboxProvider": provider}})
}

func wantInUse(t *testing.T, e *env, r result, agent string) {
	t.Helper()
	e.want(r, 409, "conflict")
	if e := r.json(t)["error"].(map[string]any); e["reason"] != "sandbox_provider_in_use" || e["details"].(map[string]any)["agentId"] != agent {
		t.Fatalf("error %v", e)
	}
}

func TestSandboxProviderSSH(t *testing.T) {
	e := newEnv(t)
	priv, host := e.sshKeys()
	in := e.createSandboxProvider("", e.project, map[string]any{"kind": "ssh",
		"config": map[string]any{"host": "10.0.0.7", "user": "paddock", "privateKey": priv, "hostKey": host}})
	id := in["id"].(string)
	if c := config(in); in["kind"] != "ssh" || c["host"] != "10.0.0.7" || c["port"] != float64(22) || c["user"] != "paddock" ||
		c["hostKey"] != host || c["idleSleepSeconds"] != float64(0) || len(c) != 5 {
		t.Fatalf("created %v", in)
	}
	if c := e.stored(id); c["privateKey"] != priv {
		t.Fatal("the stored configuration lacks the private key")
	} else if c["idleSleepSeconds"] != nil {
		t.Fatalf("the kind's idle sleep was stored: %v", c["idleSleepSeconds"])
	}
	r := e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"idleSleepSeconds": 900}})
	e.want(r, 200, "")
	if c := config(r.json(t)); c["idleSleepSeconds"] != float64(900) || e.stored(id)["idleSleepSeconds"] != float64(900) {
		t.Fatalf("after setting 900: %v, stored %v", c, e.stored(id)["idleSleepSeconds"])
	}
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"idleSleepSeconds": nil}})
	e.want(r, 200, "")
	if c := config(r.json(t)); c["idleSleepSeconds"] != float64(0) || c["host"] != "10.0.0.7" {
		t.Fatalf("after null: %v", c)
	}
	if got := e.stored(id)["idleSleepSeconds"]; got != nil {
		t.Fatalf("null left the instance's idle sleep stored: %v", got)
	}

	passphrased, err := gossh.MarshalPrivateKeyWithPassphrase(ed25519.NewKeyFromSeed(make([]byte, 32)), "", []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	full := func(k string, v any) map[string]any {
		c := map[string]any{"host": "machine.example.com", "user": "paddock", "privateKey": priv, "hostKey": host}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return map[string]any{"kind": "ssh", "config": c}
	}
	for _, tc := range []struct {
		body  map[string]any
		field string
	}{
		{full("host", nil), "config.host"},
		{full("host", ""), "config.host"},
		{full("host", "a b"), "config.host"},
		{full("host", "x:22"), "config.host"},
		{full("host", "[2001:db8::1]"), "config.host"},
		{full("host", 7), "config.host"},
		{full("port", 0), "config.port"},
		{full("port", -1), "config.port"},
		{full("port", 70000), "config.port"},
		{full("port", 22.5), "config.port"},
		{full("port", "22"), "config.port"},
		{full("user", nil), "config.user"},
		{full("user", "a@b"), "config.user"},
		{full("user", "user"), "config.user"},
		{full("privateKey", nil), "config.privateKey"},
		{full("privateKey", "not a key"), "config.privateKey"},
		{full("privateKey", host), "config.privateKey"},
		{full("privateKey", string(pem.EncodeToMemory(passphrased))), "config.privateKey"},
		{full("hostKey", nil), "config.hostKey"},
		{full("hostKey", "ssh-ed25519 nope"), "config.hostKey"},
		{full("hostKey", host+host), "config.hostKey"},
		{full("idleSleepSeconds", 1), "config.idleSleepSeconds"},
		{full("template", "t"), "config.template"},
	} {
		c := e.sandboxProviders("", e.project)
		c.body = named(tc.body)
		r := e.do(c)
		wantField(t, e, r, tc.field)
		if strings.Contains(string(r.body), "PRIVATE KEY") {
			t.Fatalf("the answer holds the key: %s", r.body)
		}
	}

	priv2, _ := e.sshKeys()
	host2 := e.newHostKey()
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"host": "other.example.com", "port": 2222, "hostKey": host2}})
	e.want(r, 200, "")
	noSecret(t, r)
	if c := config(r.json(t)); c["host"] != "other.example.com" || c["port"] != float64(2222) || c["hostKey"] != host2 || len(c) != 5 {
		t.Fatalf("config %v", c)
	}
	if c := e.stored(id); c["privateKey"] != priv {
		t.Fatal("a change without privateKey changed it")
	}
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"privateKey": priv2}})
	e.want(r, 200, "")
	noSecret(t, r)
	if c := e.stored(id); c["privateKey"] != priv2 {
		t.Fatal("the new private key is not stored")
	}
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"privateKey": "x"}}), "config.privateKey")
	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"})
	e.want(list, 200, "")
	noSecret(t, list)
	got := e.sandboxProvider("GET", "", e.project, id, nil)
	e.want(got, 200, "")
	noSecret(t, got)
}

func TestSSHOneAgent(t *testing.T) {
	e := newEnv(t)
	id := e.createSSH()
	first := e.agentOn(id)
	e.want(first, 200, "")
	a := first.json(t)["id"].(string)
	wantInUse(t, e, e.agentOn(id), a)
	b := e.createAgent(nil)["id"].(string)
	wantInUse(t, e, e.moveAgent(b, id), a)
	r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + b})
	if r.json(t)["sandboxProvider"] != "e2b" {
		t.Fatalf("a refused update changed the agent: %s", r.body)
	}
	e.want(e.moveAgent(a, id), 200, "")

	e.want(e.moveAgent(a, "e2b"), 200, "")
	e.setSandbox(a, map[string]any{"sandboxId": "ssh-1", "provider": id, "kind": "ssh", "lost": true, "state": "lost"})
	wantInUse(t, e, e.moveAgent(b, id), a)
	wantInUse(t, e, e.agentOn(id), a)
	e.want(e.moveAgent(a, id), 200, "")
	e.want(e.moveAgent(a, "e2b"), 200, "")
	e.exec(`DELETE FROM runtime_sandboxes WHERE agent_id = $1`, a)
	e.want(e.moveAgent(b, id), 200, "")
	wantInUse(t, e, e.moveAgent(a, id), b)

	e.exec(`UPDATE api_agent_registry SET state = 'deleted' WHERE id = $1`, b)
	e.setSandbox(b, map[string]any{"sandboxId": "ssh-2", "provider": id, "kind": "ssh", "deleted": true, "failures": 1,
		"problem": "list sandboxes: ssh: dial: i/o timeout"})
	for _, state := range []string{"its last delete failed: list sandboxes: ssh: dial: i/o timeout", "its delete is in progress"} {
		r = e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
			body: map[string]any{"sandboxProvider": id}, headers: map[string]string{"Idempotency-Key": "on-the-machine"}})
		wantInUse(t, e, r, b)
		msg := r.json(t)["error"].(map[string]any)["message"].(string)
		if !strings.Contains(msg, state) || !strings.Contains(msg, "fix the sandbox provider's configuration") || !strings.Contains(msg, "delete the sandbox provider") {
			t.Fatalf("the message: %s", msg)
		}
		e.setSandbox(b, map[string]any{"problem": ""})
	}
	e.exec(`DELETE FROM runtime_sandboxes WHERE agent_id = $1`, b)
	r = e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
		body: map[string]any{"sandboxProvider": id}, headers: map[string]string{"Idempotency-Key": "on-the-machine"}})
	e.want(r, 200, "")
	if r.json(t)["sandboxProvider"] != id {
		t.Fatalf("agent %s", r.body)
	}
}

func TestSSHOrphanWaitsForTrustedAccess(t *testing.T) {
	e := newEnv(t)
	id := e.createSSH()
	agent := e.createAgent(map[string]any{"sandboxProvider": id})["id"].(string)
	e.setSandbox(agent, map[string]any{"sandboxId": "ssh-gone", "provider": id, "kind": "ssh"})
	server := e.vendors.SSH
	trusted := server.HostKey()
	e.newHostKey()
	before := len(server.Ran())
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agent}), 204, "")
	e.runtime.Wait()
	if len(server.Ran()) != before {
		t.Fatal("cleanup ran a command on an untrusted SSH machine")
	}
	r := e.sandboxProvider("GET", "", e.project, id, nil)
	e.want(r, 200, "")
	orphans := r.json(t)["orphans"].([]any)
	if len(orphans) != 1 || orphans[0].(map[string]any)["agentId"] != agent || !strings.Contains(orphans[0].(map[string]any)["lastError"].(string), "requires a change") {
		t.Fatalf("orphan after the host key mismatch: %v", orphans)
	}
	wantInUse(t, e, e.agentOn(id), agent)
	server.SetHostKey(trusted)
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "ssh", "config": map[string]any{"hostKey": server.AuthorizedHostKey()}})
	e.want(r, 200, "")
	e.runtime.Tick(e.ctx)
	e.runtime.Wait()
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agent}), 404, "not_found")
	e.want(e.agentOn(id), 200, "")
}

func TestSSHOneAgentAtOnce(t *testing.T) {
	e := newEnv(t)
	for round := 0; round < 5; round++ {
		id := e.createSSH()
		var wg sync.WaitGroup
		results := make([]result, 2)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = e.do(call{method: "POST", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"sandboxProvider": id}})
			}()
		}
		wg.Wait()
		passed := 0
		for _, r := range results {
			switch r.status {
			case 200:
				passed++
			case 409:
			default:
				t.Fatalf("create %d %s", r.status, r.body)
			}
		}
		if passed != 1 {
			t.Fatalf("%d creates passed", passed)
		}

		id = e.createSSH()
		agents := []string{e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string)}
		for i, a := range agents {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = e.do(call{method: "PATCH", path: "/v1/agents/" + a, body: map[string]any{"sandboxProvider": id}})
			}()
		}
		wg.Wait()
		passed = 0
		for _, r := range results {
			switch r.status {
			case 200:
				passed++
			case 409:
			default:
				t.Fatalf("update %d %s", r.status, r.body)
			}
		}
		if passed != 1 || e.count(`SELECT count(*) FROM api_agent_registry WHERE sandbox_provider = $1`, id) != 1 {
			t.Fatalf("%d updates passed", passed)
		}
	}
}
