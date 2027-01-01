// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package e2b

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func TestRealHostBoundSecret(t *testing.T) {
	p, template := realProvider(t)
	ctx := context.Background()
	md := map[string]string{"paddock_agent_id": fmt.Sprintf("agt_e2btest_secrets_%d", time.Now().Unix()), "paddock_env": "e2btest"}
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: template, Metadata: md, Key: fmt.Sprintf("paddock-e2btest-%d", time.Now().UnixNano())})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { p.Kill(context.WithoutCancel(ctx), id) })

	stamp := fmt.Sprint(time.Now().UnixNano())
	first, second := "dummybound"+stamp+"a", "dummybound"+stamp+"b"
	placeholder := secretenv.Placeholder("DEPLOY_TOKEN")
	bearer := secretenv.SecretHost{Host: "httpbin.org"}
	basic := secretenv.SecretHost{Host: "httpbingo.org", Auth: secretenv.AuthBasic, Username: "x-access-token"}
	bind := func(v string) {
		t.Helper()
		var headers []sandbox.BoundHeader
		for _, h := range []secretenv.SecretHost{bearer, basic} {
			headers = append(headers, sandbox.BoundHeader{Host: h.Host, Header: h.HeaderName(), Auth: h.AuthKind(), Username: h.Username,
				HeaderValue: h.HeaderValue(v)})
		}
		if err := sandboxtest.Write(ctx, p, id, sandbox.Files{Secrets: sandbox.Secrets{Bound: []sandbox.BoundSecret{{Name: "DEPLOY_TOKEN", Value: v, Headers: headers}}}}); err != nil {
			t.Fatalf("write the secrets: %v", err)
		}
	}
	run := func(script string) string {
		t.Helper()
		script = "export DEPLOY_TOKEN=" + placeholder +
			" REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt; " + script
		res, err := p.RunRoot(ctx, id, "runuser -u user -- /bin/bash -c '"+strings.ReplaceAll(script, "'", `'\''`)+"'")
		if err != nil {
			t.Fatalf("run %q: %v", script, err)
		}
		return res.Stdout + res.Stderr
	}
	curl := `curl -s -m 20 -H "Authorization: Bearer $DEPLOY_TOKEN" https://httpbin.org/headers`

	bind(first)
	if got := run(curl); !strings.Contains(got, "Bearer "+first) || strings.Contains(got, placeholder) {
		t.Fatalf("curl: the bound header did not replace the placeholder: %s", got)
	}
	if got := run(`python3 -c 'import os, ssl, urllib.request as u; print(u.urlopen(u.Request("https://httpbin.org/headers", headers={"Authorization": "Bearer " + os.environ["DEPLOY_TOKEN"]}), timeout=20, context=ssl.create_default_context(cafile=os.environ["REQUESTS_CA_BUNDLE"])).read().decode())'`); !strings.Contains(got, "Bearer "+first) {
		t.Fatalf("python with the bundle of requests: %s", got)
	}
	if got := run(`node -e 'fetch("https://httpbin.org/headers", {headers: {Authorization: "Bearer " + process.env.DEPLOY_TOKEN}}).then(r => r.text()).then(console.log, e => console.log(String(e)))'`); !strings.Contains(got, "Bearer "+first) {
		t.Fatalf("node fetch: %s", got)
	}
	encoded := strings.TrimPrefix(basic.HeaderValue(first), "Basic ")
	if got := run(`cd /tmp && GIT_TRACE_CURL=1 GIT_TERMINAL_PROMPT=0 git -c http.extraHeader="Accept-Encoding: identity" ls-remote "https://x-access-token:$DEPLOY_TOKEN@httpbingo.org/anything/repo.git" 2>&1 | sed -n 's/.*<= Recv data: //p' | tr -d '\n'`); !strings.Contains(got, encoded) {
		t.Fatalf("git: the basic header did not arrive: %s", got[max(0, len(got)-3000):])
	}
	if got := run(`curl -s -m 20 -H "Authorization: Bearer $DEPLOY_TOKEN" https://postman-echo.com/headers`); strings.Contains(got, first) || !strings.Contains(got, placeholder) {
		t.Fatalf("a host without a rule: %s", got)
	}
	if got := run(`curl -s -m 20 -H "Authorization: Bearer $DEPLOY_TOKEN" http://httpbin.org/headers`); strings.Contains(got, first) {
		t.Fatalf("plain HTTP got the value: %s", got)
	}
	pattern := "dummyboun[d]" + stamp
	if got := run(`grep -rlaE '` + pattern + `' /etc /home /root /tmp /run /opt /var 2>/dev/null; for p in /proc/[0-9]*; do grep -qaE '` + pattern + `' $p/environ $p/cmdline 2>/dev/null && echo $p; done; true`); strings.TrimSpace(got) != "" {
		t.Fatalf("the sandbox holds the value before any response echoed it: %s", got)
	}

	bind(second)
	if got := run(curl); !strings.Contains(got, "Bearer "+second) {
		t.Fatalf("a value changed while awake did not reach a new connection: %s", got)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := run(curl); !strings.Contains(got, "Bearer "+second) {
		t.Fatalf("the rules after a pause and a resume: %s", got)
	}
	bind(first)
	if got := run(curl); !strings.Contains(got, "Bearer "+first) {
		t.Fatalf("the rules written again after the wake: %s", got)
	}
}
