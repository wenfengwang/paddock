// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func TestBoundSecret(t *testing.T) {
	s := setup(t)
	stamp := fmt.Sprint(time.Now().UnixNano())
	first, second, plain := "e2efirst"+stamp, "e2esecond"+stamp, "e2eplain"+stamp
	const placeholder = "paddock-placeholder-BOUND_TOKEN"
	for _, h := range harnesses {
		if h.name == "codex" || !h.selected() {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			name := "bound-" + h.name + "-" + strings.ReplaceAll(run, "-", "")
			doc := featureDoc(name, h.name, h.modelFor()) + "secrets:\n  - name: BOUND_TOKEN\n"
			ref := createTemplate(t, s, name, doc, map[string]string{"AGENTS.md": instructions})
			l, err := tryCreateAgentWith(t, s, "bound-"+h.name, paddock.CreateAgentRequest{Template: &ref, Secrets: map[string]paddock.AgentSecretInput{
				"BOUND_TOKEN": {Value: first, Hosts: &[]paddock.SecretHost{{Host: "httpbin.org"}}},
				"PLAIN_TOKEN": {Value: plain},
			}})
			if err != nil {
				t.Fatalf("create agent: %v", err)
			}

			r := l.send(sessionTarget{ExternalID: paddock.Ptr("main")}, "Run the shell command `echo TOKEN=$BOUND_TOKEN` and reply with only its output.")
			turn := l.turnOf(r.MessageID, 0)
			l.completed(turn)
			exec := func(cmd string) string {
				t.Helper()
				res, err := s.c.Agent(l.id).Exec.Run(ctxFor(t, callTimeout), paddock.ExecRequest{Command: []string{"sh", "-c", cmd}})
				if err != nil {
					t.Fatalf("exec %q: %v", cmd, err)
				}
				return res.Stdout + res.Stderr
			}
			if got := strings.TrimSpace(exec("printenv PLAIN_TOKEN")); got != plain {
				t.Errorf("a plain secret's variable is %q, want its value", got)
			}
			live, err := sessionLive(ctxFor(t, callTimeout), s.c.Session(r.SessionID))
			if err != nil {
				t.Fatalf("read the live facts: %v", err)
			}
			if live == nil {
				t.Error("the session has no live facts")
			} else {
				for _, name := range []string{"BOUND_TOKEN", "PLAIN_TOKEN"} {
					if v, ok := live.Facts.Env[name]; !ok || v != nil {
						t.Errorf("live.env %s present=%v value=%v, want null", name, ok, v)
					}
				}
			}

			if strings.TrimSpace(exec("printenv BOUND_TOKEN")) == first {
				t.Skip("this kind does not inject the header and hands the value in (395 §5.3)")
			}
			var results strings.Builder
			for _, m := range l.messages(turn, paddock.MessageKindAssistantToolResult) {
				results.Write(m.Output)
			}
			t.Logf("%s: tool results %q", h.name, truncate(results.String(), 200))
			if out := results.String(); !strings.Contains(out, placeholder) || strings.Contains(out, first) {
				t.Errorf("the agent's command output %q, want the placeholder", truncate(out, 300))
			}
			if reply := l.reply(turn); strings.Contains(reply, first) {
				t.Errorf("the agent's reply %q holds the value", truncate(reply, 300))
			}
			if out := exec("printenv BOUND_TOKEN"); strings.TrimSpace(out) != placeholder {
				t.Errorf("exec printenv: %q, want %q", out, placeholder)
			}
			if out := exec("curl -s https://httpbin.org/headers"); !strings.Contains(out, "Bearer "+first) {
				t.Errorf("curl to the bound host: %q, want Bearer <the first value>", truncate(out, 300))
			}
			if out := exec(`node -e 'fetch("https://httpbin.org/headers",{headers:{Authorization:"Bearer "+process.env.BOUND_TOKEN}}).then(r=>r.text()).then(console.log,e=>console.log("ERR",e.cause?e.cause.code:e.message))'`); !strings.Contains(out, "Bearer "+first) {
				t.Errorf("node fetch to the bound host: %q, want Bearer <the first value>", truncate(out, 300))
			}
			if out := exec(`curl -s -H "Authorization: Bearer $BOUND_TOKEN" https://postman-echo.com/headers`); strings.Contains(out, first) || !strings.Contains(out, placeholder) {
				t.Errorf("curl to an unbound host: %q, want only the placeholder", truncate(out, 300))
			}

			if _, err := s.c.Agent(l.id).Secrets.Set(ctxFor(t, callTimeout), "BOUND_TOKEN", paddock.AgentSecretInput{Value: second, Hosts: &[]paddock.SecretHost{{Host: "httpbin.org"}}}); err != nil {
				t.Fatalf("set the agent's secret: %v", err)
			}
			var last string
			for i := 0; i < 30; i++ {
				if last = exec("curl -s https://httpbin.org/headers"); strings.Contains(last, "Bearer "+second) {
					break
				}
				time.Sleep(3 * time.Second)
			}
			if !strings.Contains(last, "Bearer "+second) {
				t.Errorf("after the secret was set again the bound host got %q, want the second value", truncate(last, 300))
			}
			t.Logf("%s: the placeholder in the sandbox, the first value and then the second at the bound host", h.name)
		})
	}
}
