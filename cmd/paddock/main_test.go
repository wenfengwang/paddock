// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	templateJSON = `{"name":"repo-explainer","version":1,"harness":"claude-code","model":"claude-sonnet-5-5","description":null,"digest":"sha256:ab","createdAt":"2026-11-19T08:15:30.123Z"}`
	detailJSON   = `{"name":"repo-explainer","version":1,"harness":"claude-code","model":"claude-sonnet-5-5","description":null,"digest":"sha256:ab","createdAt":"2026-11-19T08:15:30.123Z","message":"Shorter answers;\nno more tables",` +
		`"secrets":[{"name":"GITHUB_TOKEN","description":"Reads the repositories."},{"name":"SLACK_TOKEN","description":null}]}`
	projectJSON = `{"id":"prj_test","name":"Default","createdAt":"2026-11-19T08:15:00.000Z"}`
	agentJSON   = `{"id":"agt_01jd7b3kq2v8w5x0m4n6p9r3t1","projectId":"prj_1","commit":"63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34","selfEdit":true,` +
		`"template":{"name":"repo-explainer","version":1,"latest":1},"metadata":{"team":"t"},"sandboxProvider":"main","idleSleepSeconds":null,` +
		`"sandbox":{"state":"sleeping","provider":"main","scope":"deployment","holds":null,"idleSleepSeconds":1800},"createdAt":"2026-11-19T08:16:00.000Z"}`
	versionJSON     = `{"version":` + detailJSON + `,"created":true}`
	validationError = `{"error":{"code":"invalid_request","reason":null,"message":"config.model: model provider acme has no model acme-xl",` +
		`"retryable":false,"retryAfterMs":null,"details":{"field":"config.model"}}}`
	yamlError = `{"error":{"code":"invalid_request","reason":null,"message":"config.colour: unknown field",` +
		`"retryable":false,"retryAfterMs":null,"details":{"field":"config.colour"}}}`
)

type recorded struct {
	method, path, query, body, auth, contentType, idempotencyKey, client string
}

type fake struct {
	srv      *httptest.Server
	mu       sync.Mutex
	got      []recorded
	handlers map[string]http.HandlerFunc
}

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.got = append(f.got, recorded{r.Method, r.URL.Path, r.URL.RawQuery, string(body), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("Idempotency-Key"), r.Header.Get("Paddock-Client")})
		h := f.handlers[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		w.Header().Set("Request-Id", "req_1")
		if h == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"no such route","details":{"resource":"path"}}}`)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) on(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[route] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func (f *fake) handle(route string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[route] = h
}

func (f *fake) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.got...)
}

func (f *fake) base() string { return f.srv.URL }

func (f *fake) env(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "cred_test")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	t.Setenv("PADDOCK_PROJECT", "prj_test")
}

type result struct {
	code           int
	stdout, stderr string
	opened         []string
	slept          []time.Duration
}

func run(t *testing.T, args ...string) result {
	t.Helper()
	return runWith(t, runOpts{}, args...)
}

type runOpts struct {
	ctx      context.Context
	stdin    string
	terminal bool
	also     io.Writer // gets stdout too
}

func runWith(t *testing.T, o runOpts, args ...string) result {
	t.Helper()
	if o.ctx == nil {
		o.ctx = context.Background()
	}
	var out, errOut bytes.Buffer
	var res result
	a := &app{
		stdout: &out, stderr: &errOut,
		stdin:         strings.NewReader(o.stdin),
		stdinTerminal: func() bool { return o.terminal },
		openBrowser:   func(u string) error { res.opened = append(res.opened, u); return nil },
		sleep:         func(_ context.Context, d time.Duration) error { res.slept = append(res.slept, d); return nil },
		hostname:      func() (string, error) { return "ada-macbook", nil },
		tz:            time.FixedZone("", 8*3600),
	}
	if o.also != nil {
		a.stdout = io.MultiWriter(&out, o.also)
	}
	res.code = a.run(o.ctx, args)
	res.stdout, res.stderr = out.String(), errOut.String()
	return res
}

func TestErrorsPrintCodeMessageFieldsAndRequestID(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/projects/prj_test/templates/repo-explainer/versions", 400, validationError)
	path := writeTemplate(t)

	r := run(t, "templates", "create", path)
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("error: %+v", r)
	}
	want := "error: invalid_request: config.model: model provider acme has no model acme-xl\n  field: config.model\n  request: req_1\n"
	if r.stderr != want {
		t.Errorf("stderr = %q, want %q", r.stderr, want)
	}
	f.on("POST /v1/projects/prj_test/templates/repo-explainer/versions", 400, yamlError)
	r = run(t, "templates", "create", path)
	if want := "error: invalid_request: config.colour: unknown field\n  field: config.colour\n  request: req_1\n"; r.code != 1 || r.stderr != want {
		t.Errorf("yaml error: stderr = %q, want %q", r.stderr, want)
	}
	f.on("POST /v1/projects/prj_test/templates/repo-explainer/versions", 400, validationError)
	r = run(t, "templates", "create", path, "--json")
	var body struct {
		Error struct {
			Code      string         `json:"code"`
			RequestID string         `json:"requestId"`
			Details   map[string]any `json:"details"`
		} `json:"error"`
	}
	if r.code != 1 || json.Unmarshal([]byte(r.stderr), &body) != nil || body.Error.Code != "invalid_request" ||
		body.Error.RequestID != "req_1" || body.Error.Details["field"] != "config.model" {
		t.Fatalf("json error: %+v", r)
	}
}

func TestAnIDThatLeadsElsewhereSendsNothing(t *testing.T) {
	f := newFake(t)
	f.env(t)
	for line, field := range map[string]string{
		"projects delete ..": "projectId", "agents delete ..": "agentId", "agents secrets delete agt_1 ..": "secret", "sessions delete .": "sessionId",
		"templates delete ..": "name", "model-providers delete ..": "name", "sandbox-providers delete ..": "id",
	} {
		want := "error: invalid_request: " + field + ` must be a non-empty string, not "." or ".."` + "\n  field: " + field + "\n"
		if r := run(t, strings.Fields(line)...); r.code != 1 || r.stderr != want {
			t.Errorf("%s: %+v", line, r)
		}
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
}

func TestUsageErrors(t *testing.T) {
	f := newFake(t)
	f.env(t)
	for _, args := range [][]string{
		{},
		{"nope"},
		{"templates"},
		{"templates", "create"},
		{"templates", "get"},
		{"agents", "get"},
		{"agents", "list", "--bogus"},
		{"config", "set", "--agent", "agt_1"},
		{"sessions", "send", "ses_1"},
		{"sessions", "send", "ses_1", "--new", "hi"},
		{"events", "list"},
		{"events", "list", "agt_1", "--session", "ses_1"},
		{"config", "get"},
		{"config", "get", "--agent", "agt_1", "--session", "ses_1"},
		{"config", "mcp", "disable", "github", "--session", "ses_1", "--reset-sessions"},
		{"config", "marketplace", "enable", "acme", "--agent", "agt_1"},
		{"agents", "update", "agt_1"},
		{"agents", "update", "agt_1", "--idle-sleep", "soon"},
		{"agents", "create", "--secret-host", "TOKEN=api.github.com"},
		{"templates", "delete", "t@x"},
		{"exec", "agt_1"},
		{"tokens", "create", "--author", "usr_1", "--grant", "sessions:send"},
		{"tokens", "create", "--agent", "agt_1", "--session", "ses_1", "--author", "usr_1"},
		{"tokens", "create", "--agent", "agt_1", "--grant", "sessions:send"},
		{"questions", "answer", "ses_1", "evt_1"},
		{"auth", "whoami"},
	} {
		if r := run(t, args...); r.code != 2 || !strings.Contains(r.stderr, "paddock") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatalf("usage errors sent requests: %v", f.requests())
	}
	if r := run(t, "bogus"); r.code != 2 || !strings.HasPrefix(r.stderr, `paddock: unknown command "bogus"`) ||
		!strings.Contains(r.stderr, "Usage:") {
		t.Fatalf("unknown command: %+v", r)
	}
	if r := run(t, "templates"); r.code != 2 || !strings.HasPrefix(r.stderr, "paddock: templates needs a subcommand") {
		t.Fatalf("group alone: %+v", r)
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"templates", "create"}, []string{"paddock templates create: want 1 argument(s), got 0\n",
			"Usage: paddock templates create DIR [--message TEXT] [--project PROJECT] [--json]\n", "  --project PROJECT\n"}},
		{[]string{"sessions", "send", "ses_1"}, []string{"paddock sessions send: want 2 argument(s), got 1\n", "Usage: paddock sessions send SESSION TEXT|- [--attach FILE[=TYPE]]... [--message-id ID] [--json]\n"}},
	} {
		r := run(t, c.args...)
		for _, want := range c.want {
			if r.code != 2 || !strings.Contains(r.stderr, want) {
				t.Errorf("%v: stderr lacks %q: %+v", c.args, want, r)
			}
		}
	}
	if r := run(t, "version"); r.code != 0 || !strings.Contains(r.stdout, "paddock") {
		t.Fatalf("version: %+v", r)
	}
}

func TestHelp(t *testing.T) {
	f := newFake(t)
	f.env(t)
	for _, args := range [][]string{{"templates", "create", "--help"}, {"templates", "create", "dir", "-h"}} {
		r := run(t, args...)
		if r.code != 0 || r.stderr != "" || !strings.HasPrefix(r.stdout, "Usage: paddock templates create DIR [--message TEXT] [--project PROJECT] [--json]\n") ||
			!strings.Contains(r.stdout, "\n  --project PROJECT\n") || !strings.Contains(r.stdout, "\n  --json\n") || strings.Contains(r.stdout, " \n") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	if r := run(t, "agents", "get", "--help"); r.code != 0 || !strings.HasPrefix(r.stdout, "Usage: paddock agents get AGENT [--json]\n") {
		t.Errorf("agents get --help: %+v", r)
	}
	if r := run(t, "exec", "--help"); r.code != 0 || !strings.HasPrefix(r.stdout, "Usage: paddock exec AGENT") {
		t.Errorf("exec --help: %+v", r)
	}
	for _, args := range [][]string{{"--help"}, {"help"}, {"templates", "--help"}, {"auth", "-h"}} {
		if r := run(t, args...); r.code != 0 || !strings.Contains(r.stdout, "paddock templates create") || !strings.Contains(r.stdout, "paddock terminal AGENT") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatalf("help sent requests: %v", f.requests())
	}
}

func TestEveryFlagIsExplained(t *testing.T) {
	unused := maps.Clone(flagHelp)
	for _, k := range commands() {
		k.flags().VisitAll(func(f *flag.Flag) {
			if f.Usage == "" {
				t.Errorf("paddock %s: --%s has no text in flagHelp", k.name(), f.Name)
			}
			row := k.name() + " --" + f.Name
			if _, own := flagHelp[row]; !own {
				row = f.Name
			}
			delete(unused, row)
		})
	}
	for row := range unused {
		t.Errorf("flagHelp explains %q, which no command takes", row)
	}
}

func TestTemplatesListAndGet(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.handlers["GET /v1/projects/prj_test/templates"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			fmt.Fprintf(w, `{"data":[%s],"nextCursor":"c2"}`, templateJSON)
			return
		}
		other := strings.NewReplacer(`"repo-explainer"`, `"triage"`).Replace(templateJSON)
		fmt.Fprintf(w, `{"data":[%s],"nextCursor":null}`, other)
	}
	r := run(t, "templates", "list")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.Contains(lines[0], "CREATED") || strings.Fields(lines[1])[0] != "repo-explainer@1" ||
		strings.Fields(lines[2])[0] != "triage@1" ||
		!strings.Contains(r.stdout, "2026-11-19 16:15:30 +08:00") {
		t.Fatalf("list: %+v", r)
	}
	r = run(t, "templates", "list", "--json")
	var list []map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &list) != nil || len(list) != 2 {
		t.Fatalf("list json: %+v", r)
	}

	f.on("GET /v1/projects/prj_test/templates/repo-explainer/versions/1", 200, detailJSON)
	f.on("GET /v1/projects/prj_test/templates/repo-explainer/versions/1/definition", 200,
		`{"data":[{"path":"AGENTS.md","size":24},{"path":"paddock.yaml","size":330}],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_test/templates/repo-explainer", 200, templateJSON)
	for _, ref := range []string{"repo-explainer@1", "repo-explainer"} {
		r = run(t, "templates", "get", ref)
		for _, want := range []string{"repo-explainer@1", "sha256:ab", "\nmessage:   Shorter answers;\n           no more tables\n",
			"\nsecrets:\n  GITHUB_TOKEN: Reads the repositories.\n  SLACK_TOKEN: -\nfiles:\n  AGENTS.md (24 bytes)\n  paddock.yaml (330 bytes)\n"} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("get %s lacks %q:\n%s", ref, want, r.stdout)
			}
		}
	}
	r = run(t, "templates", "get", "repo-explainer", "--json")
	var detail readTemplate
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &detail) != nil || len(detail.Version.Secrets) != 2 || len(detail.Files) != 2 {
		t.Fatalf("get json: %+v", r)
	}
}

func TestEmptyLists(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/projects/prj_test/templates", 200, `{"data":[],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_test/agents", 200, `{"data":[],"nextCursor":null}`)
	for _, c := range []struct{ group, want string }{{"templates", "No templates.\n"}, {"agents", "No agents.\n"}} {
		if r := run(t, c.group, "list"); r.code != 0 || r.stdout != c.want {
			t.Errorf("%s list: %+v", c.group, r)
		}
		if r := run(t, c.group, "list", "--json"); r.code != 0 || r.stdout != "[]\n" {
			t.Errorf("%s list --json: %+v", c.group, r)
		}
	}
}

func TestNoCredential(t *testing.T) {
	f := newFake(t)
	f.on("GET /v1/projects/prj_test/agents", 200, `{"data":[],"nextCursor":null}`)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	writeCLICredentials(t, `{"baseUrl":"`+f.base()+`","project":"prj_test"}`)
	r := run(t, "agents", "list")
	if r.code != 0 {
		t.Fatalf("no credential: %+v", r)
	}
	got := f.requests()
	if len(got) != 1 || got[0].auth != "" {
		t.Fatalf("requests %+v", got)
	}
	r = run(t, "auth", "status")
	if r.code != 1 || !strings.Contains(r.stdout, "Credential  none") {
		t.Fatalf("status without a credential: %+v", r)
	}
}

func deviceFake(t *testing.T, polls ...string) *fake {
	f := newFake(t)
	t.Setenv("PADDOCK_LOGIN_URL", f.base()+"/login")
	f.on("POST /login/device/code", 200, `{"deviceCode":"dc_secret","userCode":"WDJB-MJHT","verificationUri":"https://console.test/cli",`+
		`"verificationUriComplete":"https://console.test/cli?code=WDJB-MJHT","expiresIn":600,"interval":5}`)
	var n int
	var mu sync.Mutex
	f.handlers["POST /login/device/token"] = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reason := polls[min(n, len(polls)-1)]
		n++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if reason == "ok" {
			fmt.Fprintf(w, `{"credential":"cred_FROMLOGIN0123456789abcdefghijklmnopqrstu","baseUrl":%q}`, f.base()+"/")
			return
		}
		if reason == "nobase" {
			fmt.Fprint(w, `{"credential":"cred_FROMLOGIN0123456789abcdefghijklmnopqrstu"}`)
			return
		}
		if reason == "badbase" {
			fmt.Fprint(w, `{"credential":"cred_FROMLOGIN0123456789abcdefghijklmnopqrstu","baseUrl":"file:///v1"}`)
			return
		}
		if reason == "versioned" {
			fmt.Fprintf(w, `{"credential":"cred_FROMLOGIN0123456789abcdefghijklmnopqrstu","baseUrl":%q}`, f.base()+"/v1/")
			return
		}
		if reason == "empty" {
			fmt.Fprint(w, `{}`)
			return
		}
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":{"code":"invalid_request","reason":%q,"message":"m","retryable":false,"retryAfterMs":null,"details":{}}}`, reason)
	}
	f.on("GET /v1/projects", 200, `{"data":[`+projectJSON+`],"nextCursor":null}`)
	return f
}

func TestAuthLogin(t *testing.T) {
	f := deviceFake(t, "authorization_pending", "slow_down", "ok")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")

	r := run(t, "auth", "login")
	if r.code != 0 {
		t.Fatalf("login: %+v", r)
	}
	if len(r.opened) != 1 || r.opened[0] != "https://console.test/cli?code=WDJB-MJHT" {
		t.Fatalf("opened = %v", r.opened)
	}
	if fmt.Sprint(r.slept) != "[5s 5s 10s]" {
		t.Fatalf("slept = %v, want the interval, then 5 s more after slow_down", r.slept)
	}
	for _, want := range []string{"WDJB-MJHT", "https://console.test/cli?code=WDJB-MJHT", "Logged in to " + f.base() + ".\n",
		"Default project: prj_test (Default).\n", filepath.Join(dir, "paddock", "client", "credentials")} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(strings.ToLower(r.stdout), "copy") ||
		!strings.Contains(r.stdout, "Open https://console.test/cli?code=WDJB-MJHT in your browser (opened for you).\n") ||
		!strings.Contains(r.stdout, "Check that the page shows the code WDJB-MJHT, then confirm.\n") {
		t.Errorf("login prompt:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout+r.stderr, "cred_FROMLOGIN") || strings.Contains(r.stdout+r.stderr, "dc_secret") {
		t.Fatal("login printed a secret")
	}
	got := f.requests()
	if got[0].path != "/login/device/code" || got[0].body != `{"hostname":"ada-macbook"}` || got[0].auth != "" {
		t.Fatalf("code request = %+v", got[0])
	}
	if got[1].body != `{"deviceCode":"dc_secret"}` {
		t.Fatalf("poll = %+v", got[1])
	}
	last := got[len(got)-1]
	if last.path != "/v1/projects" || last.auth != "Bearer cred_FROMLOGIN0123456789abcdefghijklmnopqrstu" {
		t.Fatalf("the credential is not used after login: %+v", last)
	}

	path := filepath.Join(dir, "paddock", "client", "credentials")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file: %v %v", info, err)
	}
	if d, _ := os.Stat(filepath.Dir(path)); d.Mode().Perm() != 0o700 {
		t.Fatalf("credentials dir mode = %v", d.Mode().Perm())
	}
	var creds map[string]string
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &creds) != nil || creds["credential"] != "cred_FROMLOGIN0123456789abcdefghijklmnopqrstu" || creds["baseUrl"] != f.base() || creds["project"] != "prj_test" {
		t.Fatalf("credentials = %s", data)
	}

	r = run(t, "auth", "status")
	if r.code != 0 || !strings.Contains(r.stdout, "cred…rstu") || strings.Contains(r.stdout, "cred_FROMLOGIN") ||
		!strings.Contains(r.stdout, "credentials file") || !strings.Contains(r.stdout, f.base()) || !strings.Contains(r.stdout, "valid") ||
		!strings.Contains(r.stdout, "Project     prj_test  (credentials file ") {
		t.Fatalf("status: %+v", r)
	}
	t.Setenv("PADDOCK_CREDENTIAL", "cred_ENVKEY0123456789abcdefghijklmnopqrstuvw")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	t.Setenv("PADDOCK_PROJECT", "prj_env")
	r = run(t, "auth", "status", "--json")
	var st map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &st) != nil || st["credentialSource"] != "env" || st["baseUrlSource"] != "env" ||
		st["project"] != "prj_env" || st["projectSource"] != "env" ||
		st["valid"] != true || strings.Contains(r.stdout, "ENVKEY0123456789") {
		t.Fatalf("status json: %+v", r)
	}

	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	if r := run(t, "auth", "logout"); r.code != 0 {
		t.Fatalf("logout: %+v", r)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("credentials still there: %v", err)
	}
	t.Setenv("PADDOCK_BASE_URL", f.base())
	if r := run(t, "auth", "status"); !strings.Contains(r.stdout, "Credential  none") {
		t.Fatalf("status after logout: %+v", r)
	}
	t.Setenv("PADDOCK_BASE_URL", "")
	if r := run(t, "auth", "logout"); r.code != 0 {
		t.Fatalf("second logout: %+v", r)
	}
}

func TestAuthLoginExpired(t *testing.T) {
	f := deviceFake(t, "authorization_pending", "expired_token")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, "paddock auth login") {
		t.Fatalf("expired: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "paddock", "client", "credentials")); !os.IsNotExist(err) {
		t.Fatal("an expired login wrote credentials")
	}
}

func TestAuthLoginNoCredential(t *testing.T) {
	f := deviceFake(t, "empty")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, "returned no credential") {
		t.Fatalf("no credential: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "paddock", "client", "credentials")); !os.IsNotExist(err) {
		t.Fatal("a login without a credential wrote credentials")
	}
	for _, req := range f.requests() {
		if req.path == "/v1/projects" {
			t.Fatalf("listed projects without a credential: %+v", req)
		}
	}
}

func TestAuthLoginNoBaseURL(t *testing.T) {
	f := deviceFake(t, "nobase")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, "no baseUrl") {
		t.Fatalf("no baseUrl: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "paddock", "client", "credentials")); !os.IsNotExist(err) {
		t.Fatal("a login without a base URL wrote credentials")
	}
}

func TestAuthLoginVersionedBaseURL(t *testing.T) {
	f := deviceFake(t, "versioned")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, "/device/token returned baseUrl") || !strings.Contains(r.stderr, "ends in /v1") {
		t.Fatalf("versioned baseUrl: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "paddock", "client", "credentials")); !os.IsNotExist(err) {
		t.Fatal("a login with a /v1 base URL wrote credentials")
	}
	for _, req := range f.requests() {
		if req.path == "/v1/projects" {
			t.Fatal("a login with a /v1 base URL called the API")
		}
	}
}

func TestAuthLoginBadBaseURL(t *testing.T) {
	f := deviceFake(t, "badbase")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, `returned baseUrl "file:///v1"`) || strings.Contains(r.stderr, "not accepted") {
		t.Fatalf("bad baseUrl: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "paddock", "client", "credentials")); !os.IsNotExist(err) {
		t.Fatal("a login with a bad base URL wrote credentials")
	}
	for _, req := range f.requests() {
		if req.path == "/v1/projects" {
			t.Fatalf("listed projects at a bad base URL: %+v", req)
		}
	}
}

func TestAuthLoginNeedsURL(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_LOGIN_URL", "")
	r := run(t, "auth", "login")
	if r.code != 2 || !strings.Contains(r.stderr, "--url") || !strings.Contains(r.stderr, "PADDOCK_LOGIN_URL") || !strings.Contains(r.stderr, "PADDOCK_CREDENTIAL") {
		t.Fatalf("no login URL: %+v", r)
	}
}

func TestAuthLoginURLFlag(t *testing.T) {
	f := deviceFake(t, "ok")
	t.Setenv("PADDOCK_LOGIN_URL", "http://127.0.0.1:1/unused")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	r := run(t, "auth", "login", "--url", f.base()+"/login/", "--no-browser")
	if r.code != 0 || f.requests()[0].path != "/login/device/code" {
		t.Fatalf("login with --url: %+v", r)
	}
}

func TestAuthStatusRefusedCredential(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/projects", 401, `{"error":{"code":"unauthenticated","message":"the credential is not accepted","details":{}}}`)
	r := run(t, "auth", "status", "--json")
	var st map[string]any
	if r.code != 1 || json.Unmarshal([]byte(r.stdout), &st) != nil || st["valid"] != false || st["credentialSource"] != "env" {
		t.Fatalf("refused: %+v", r)
	}
	r = run(t, "auth", "status")
	if r.code != 1 || !strings.Contains(r.stderr, "unauthenticated") {
		t.Fatalf("refused text: %+v", r)
	}
}

func TestMaskCredential(t *testing.T) {
	for in, want := range map[string]string{
		"cred_abcdEFGHijklMNOPqrstUVWXyz0123456789wxyz": "cred…wxyz",
		"short": "****",
	} {
		if got := maskCredential(in); got != want {
			t.Errorf("maskCredential(%q) = %q, want %q", in, got, want)
		}
	}
}

func writeCLICredentials(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := filepath.Join(dir, "paddock", "client", "credentials")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLookupPairsTheFile(t *testing.T) {
	writeCLICredentials(t, `{"credential":"cred_file","baseUrl":"http://localhost:8080","project":"prj_file"}`)

	t.Setenv("PADDOCK_CREDENTIAL", "cred_env")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	a := &app{}
	u, err := a.lookup()
	if err == nil || !strings.Contains(err.Error(), "PADDOCK_BASE_URL") || u.credential != (setting{"cred_env", "env"}) || u.baseURL.value != "" || u.project.value != "" {
		t.Fatalf("env key without a base URL: %+v %v", u, err)
	}

	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "http://staging.test")
	u, err = a.lookup()
	if u.credential.value != "" || u.baseURL != (setting{"http://staging.test", "env"}) || u.project.value != "" || err != nil {
		t.Fatalf("other base URL: %+v %v", u, err)
	}

	t.Setenv("PADDOCK_BASE_URL", "http://localhost:8080/")
	u, err = a.lookup()
	if err != nil || u.credential != (setting{"cred_file", "file"}) || u.baseURL != (setting{"http://localhost:8080", "env"}) ||
		u.project != (setting{"prj_file", "file"}) {
		t.Fatalf("same base URL: %+v %v", u, err)
	}
	t.Setenv("PADDOCK_BASE_URL", "")
	u, err = a.lookup()
	if err != nil || u.credential != (setting{"cred_file", "file"}) || u.baseURL != (setting{"http://localhost:8080", "file"}) ||
		u.project != (setting{"prj_file", "file"}) {
		t.Fatalf("file: %+v %v", u, err)
	}
}

func TestProjectOrder(t *testing.T) {
	f := newFake(t)
	f.env(t)
	writeCLICredentials(t, `{"credential":"cred_file","baseUrl":"`+f.base()+`","project":"prj_file"}`)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	for _, p := range []string{"prj_flag", "prj_env", "prj_file"} {
		f.on("GET /v1/projects/"+p+"/agents", 200, `{"data":[],"nextCursor":null}`)
	}
	f.on("GET /v1/projects/prj_flag/templates", 200, `{"data":[],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_flag/sessions", 200, `{"data":[],"nextCursor":null}`)
	f.on("POST /v1/projects/prj_flag/tokens", 200, `{"token":"tok_value","id":"tok_1","projectId":"prj_flag","agents":[],"session":"ses_1",`+
		`"grants":[],"author":{"kind":"user","id":"usr_1"},"expiresAt":"2026-11-19T09:16:00.000Z"}`)
	last := func() string { got := f.requests(); return got[len(got)-1].path }

	t.Setenv("PADDOCK_PROJECT", "")
	if r := run(t, "agents", "list"); r.code != 0 || last() != "/v1/projects/prj_file/agents" {
		t.Fatalf("file: %+v %s", r, last())
	}
	t.Setenv("PADDOCK_PROJECT", "prj_env")
	if r := run(t, "agents", "list"); r.code != 0 || last() != "/v1/projects/prj_env/agents" {
		t.Fatalf("env: %+v %s", r, last())
	}
	if r := run(t, "agents", "list", "--project", "prj_flag"); r.code != 0 || last() != "/v1/projects/prj_flag/agents" {
		t.Fatalf("flag: %+v %s", r, last())
	}
	if r := run(t, "templates", "list", "--project", "prj_flag"); r.code != 0 || last() != "/v1/projects/prj_flag/templates" {
		t.Fatalf("templates flag: %+v %s", r, last())
	}
	if r := run(t, "sessions", "list", "--project", "prj_flag"); r.code != 0 || last() != "/v1/projects/prj_flag/sessions" {
		t.Fatalf("sessions flag: %+v %s", r, last())
	}
	if r := run(t, "tokens", "create", "--session", "ses_1", "--author", "usr_1", "--project", "prj_flag"); r.code != 0 || last() != "/v1/projects/prj_flag/tokens" {
		t.Fatalf("tokens flag: %+v %s", r, last())
	}
	if r := run(t, "sessions", "watch", "--help"); r.code != 0 || strings.Contains(r.stdout, "-project") {
		t.Fatalf("sessions watch takes no --project: %+v", r)
	}
	if r := run(t, "agents", "get", "agt_1", "--project", "prj_flag"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --project") {
		t.Fatalf("a command under an agent takes no project: %+v", r)
	}
}

func TestNoProject(t *testing.T) {
	f := newFake(t)
	f.env(t)
	t.Setenv("PADDOCK_PROJECT", "")
	dir := writeTemplate(t)
	for _, args := range [][]string{{"agents", "list"}, {"agents", "create"}, {"templates", "list"}, {"templates", "get", "repo-explainer"},
		{"templates", "get", "repo-explainer@1"}, {"templates", "create", dir}} {
		r := run(t, args...)
		if r.code != 1 || !strings.Contains(r.stderr, "no project: pass --project PROJECT, set PADDOCK_PROJECT, or choose a default with paddock projects use PROJECT") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatalf("a command with no project sent requests: %v", f.requests())
	}
}

func TestBrokenCredentialsFile(t *testing.T) {
	f := deviceFake(t, "ok")
	f.on("GET /v1/projects/prj_test/agents", 200, `{"data":[],"nextCursor":null}`)
	path := writeCLICredentials(t, `not json`)

	t.Setenv("PADDOCK_CREDENTIAL", "cred_test")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	t.Setenv("PADDOCK_PROJECT", "prj_test")
	if r := run(t, "agents", "list"); r.code != 0 {
		t.Fatalf("env key with a broken file: %+v", r)
	}

	t.Setenv("PADDOCK_CREDENTIAL", "")
	r := run(t, "auth", "status")
	if r.code != 1 || !strings.Contains(r.stderr, path) || !strings.Contains(r.stderr, "paddock auth logout") {
		t.Fatalf("status with a broken file: %+v", r)
	}

	if r := run(t, "auth", "login"); r.code != 0 {
		t.Fatalf("login over a broken file: %+v", r)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "cred_FROMLOGIN") {
		t.Fatalf("credentials = %s", data)
	}
}

func TestAuthLoginRefusedCredentialKeepsTheFile(t *testing.T) {
	f := deviceFake(t, "ok")
	f.on("GET /v1/projects", 401, `{"error":{"code":"unauthenticated","message":"the credential is not accepted","details":{}}}`)
	old := `{"credential":"cred_old","baseUrl":"` + f.base() + `"}`
	path := writeCLICredentials(t, old)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	r := run(t, "auth", "login")
	if r.code != 1 || !strings.Contains(r.stderr, "unauthenticated") {
		t.Fatalf("login: %+v", r)
	}
	if data, _ := os.ReadFile(path); string(data) != old {
		t.Fatalf("credentials replaced: %s", data)
	}
}

func TestOpenableURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://console.paddockai.dev/cli?code=WDJB-MJHT": true,
		"http://localhost:3000/cli?code=WDJB-MJHT":         true,
		"http://127.0.0.1:3000/cli":                        true,
		"http://[::1]:3000/cli":                            true,
		"http://console.test/cli":                          false,
		"file:///etc/passwd":                               false,
		"javascript:alert(1)":                              false,
		"vscode://open":                                    false,
		"/Applications/Calculator.app":                     false,
		"https://":                                         false,
		"":                                                 false,
	} {
		if got := openable(u); got != want {
			t.Errorf("openable(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestAuthLoginDoesNotOpenOtherSchemes(t *testing.T) {
	f := deviceFake(t, "ok")
	f.on("POST /login/device/code", 200, `{"deviceCode":"dc_secret","userCode":"WDJB-MJHT","verificationUri":"file:///tmp/x",`+
		`"verificationUriComplete":"file:///tmp/x?code=WDJB-MJHT","expiresIn":600,"interval":5}`)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	r := run(t, "auth", "login")
	if r.code != 0 || len(r.opened) != 0 || !strings.Contains(r.stdout, "file:///tmp/x?code=WDJB-MJHT") {
		t.Fatalf("login: %+v", r)
	}
}

func TestUnknownFlags(t *testing.T) {
	f := newFake(t)
	f.env(t)
	path := writeTemplate(t)
	for _, c := range []struct {
		args []string
		flag string
	}{
		{[]string{"auth", "login", "--no-browser-typo"}, "--no-browser-typo"},
		{[]string{"auth", "login", "--bogus"}, "--bogus"},
		{[]string{"auth", "login", "--base-url", f.base()}, "--base-url"},
		{[]string{"auth", "login", "--json"}, "--json"},
		{[]string{"auth", "status", "--bogus"}, "--bogus"},
		{[]string{"auth", "logout", "--bogus=1"}, "--bogus"},
		{[]string{"templates", "create", path, "-z"}, "-z"},
		{[]string{"templates", "list", "-bogus"}, "--bogus"},
		{[]string{"templates", "get", "repo-explainer", "--bogus"}, "--bogus"},
		{[]string{"agents", "create", "--bogus"}, "--bogus"},
		{[]string{"sessions", "send", "ses_1", "hi", "--bogus"}, "--bogus"},
		{[]string{"config", "get", "--agent", "agt_1", "--bogus"}, "--bogus"},
		{[]string{"agents", "list", "--bogus"}, "--bogus"},
		{[]string{"agents", "get", "agt_1", "--bogus"}, "--bogus"},
		{[]string{"agents", "delete", "agt_1", "--bogus"}, "--bogus"},
	} {
		r := run(t, c.args...)
		name := c.args[0] + " " + c.args[1]
		if want := "paddock " + name + ": unknown flag " + c.flag + "\n\nUsage: paddock " + name; r.code != 2 ||
			!strings.HasPrefix(r.stderr, want) || r.stdout != "" || len(r.opened) != 0 {
			t.Errorf("%v: want exit 2 and stderr starting %q, got %+v", c.args, want, r)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatalf("unknown flags sent requests: %v", f.requests())
	}
}

func TestAuthLoginNoBrowser(t *testing.T) {
	for _, c := range []struct {
		name     string
		args     []string
		headless bool
	}{
		{name: "flag", args: []string{"--no-browser"}},
		{name: "no display", headless: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := deviceFake(t, "authorization_pending", "ok")
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("PADDOCK_CREDENTIAL", "")
			t.Setenv("PADDOCK_BASE_URL", f.base())
			var out, errOut bytes.Buffer
			var opened []string
			a := &app{
				stdout: &out, stderr: &errOut,
				openBrowser: func(u string) error { opened = append(opened, u); return nil },
				sleep:       func(context.Context, time.Duration) error { return nil },
				hostname:    func() (string, error) { return "ada-macbook", nil },
				headless:    func() bool { return c.headless },
			}
			code := a.run(context.Background(), append([]string{"auth", "login"}, c.args...))
			if code != 0 || len(opened) != 0 {
				t.Fatalf("code %d, opened %v, stderr %s", code, opened, errOut.String())
			}
			for _, want := range []string{"Open https://console.test/cli?code=WDJB-MJHT in a browser.\n",
				"Check that the page shows the code WDJB-MJHT, then confirm.\n", "Waiting for approval", "Logged in to"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, out.String())
				}
			}
		})
	}
	f := deviceFake(t, "ok")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	if r := run(t, "auth", "login"); r.code != 0 || len(r.opened) != 1 {
		t.Fatalf("browser login: %+v", r)
	}
}

func TestNoDisplay(t *testing.T) {
	for _, c := range []struct {
		goos, display, wayland, browser string
		want                            bool
	}{
		{"linux", "", "", "", true},
		{"linux", ":0", "", "", false},
		{"linux", "", "wayland-0", "", false},
		{"linux", "", "", "/vscode/bin/helpers/browser.sh", false},
		{"darwin", "", "", "", false},
		{"windows", "", "", "", false},
	} {
		env := map[string]string{"DISPLAY": c.display, "WAYLAND_DISPLAY": c.wayland, "BROWSER": c.browser}
		if got := noDisplay(c.goos, func(k string) string { return env[k] }); got != c.want {
			t.Errorf("noDisplay(%+v) = %v, want %v", c, got, c.want)
		}
	}
}

func TestEveryRequestCarriesTheCLIClient(t *testing.T) {
	f := deviceFake(t, "ok")
	f.on("GET /v1/projects/prj_test/agents", 200, `{"data":[],"nextCursor":null}`)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	if r := run(t, "auth", "login"); r.code != 0 {
		t.Fatalf("login: %+v", r)
	}
	if r := run(t, "agents", "list"); r.code != 0 {
		t.Fatalf("agents list: %+v", r)
	}
	got := f.requests()
	if len(got) < 3 {
		t.Fatalf("requests %+v", got)
	}
	for _, r := range got {
		if r.client != "cli/"+version {
			t.Fatalf("%s %s: Paddock-Client = %q, want %q", r.method, r.path, r.client, "cli/"+version)
		}
	}
}
