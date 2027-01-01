// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"go.paddockai.dev/paddock"

	root "github.com/wenfengwang/paddock"
)

type row struct {
	harness string
	models  []string
}

func (r row) model() string { return r.models[0] }

func (r row) name() string { return r.harness + "@" + strings.Join(r.models, ">") }

func (r row) checksLowEffort() bool {
	return r.model() == "claude-sonnet-5-5" && (r.harness == "claude-code" || r.harness == "pi")
}

func vendorOf(model string) string {
	switch {
	case strings.HasPrefix(model, "claude-"):
		return "anthropic"
	case strings.HasPrefix(model, "gemini-"):
		return "gemini"
	}
	return "openai"
}

func translated(harness, model string) bool {
	switch harness {
	case "claude-code":
		return vendorOf(model) != "anthropic"
	case "codex":
		return vendorOf(model) != "openai"
	}
	return vendorOf(model) == "gemini"
}

type difference int

const (
	noRetryOn429 difference = iota
	noReasoningState
)

// section9 holds the differences of spec 811 section 9 that change what the
// matrix asserts, each with the harness and the vendor it names.
var section9 = map[difference]struct{ harness, vendor string }{
	noRetryOn429:     {"pi", "gemini"},
	noReasoningState: {"codex", "anthropic"},
}

func differs(d difference, harness, model string) bool {
	w := section9[d]
	return w.harness == harness && w.vendor == vendorOf(model)
}

var matrixRows = []row{
	{"claude-code", []string{"claude-sonnet-5-5"}},
	{"claude-code", []string{"gpt-5.5"}},
	{"claude-code", []string{"gemini-4-hydrogen"}},
	{"claude-code", []string{"gemini-4-carbon"}},
	{"codex", []string{"gpt-5.5"}},
	{"codex", []string{"claude-opus-5-5"}},
	{"codex", []string{"gemini-4-hydrogen"}},
	{"codex", []string{"gemini-4-carbon"}},
	{"pi", []string{"claude-sonnet-5-5"}},
	{"pi", []string{"gpt-5.5"}},
	{"pi", []string{"gemini-4-hydrogen"}},
}

var switchRows = []row{
	{"claude-code", []string{"claude-sonnet-5-5", "gpt-5.5", "claude-sonnet-5-5"}},
	{"claude-code", []string{"claude-sonnet-5-5", "gemini-4-hydrogen", "claude-sonnet-5-5"}},
	{"codex", []string{"gpt-5.5", "claude-opus-5-5", "gpt-5.5"}},
	{"codex", []string{"gpt-5.5", "gemini-4-hydrogen", "gpt-5.5"}},
	{"pi", []string{"claude-sonnet-5-5", "gemini-4-hydrogen", "claude-sonnet-5-5"}},
}

func parseRows(spec string) []row {
	var out []row
	for _, f := range strings.Split(spec, ",") {
		h, m, ok := strings.Cut(strings.TrimSpace(f), "@")
		if ok {
			out = append(out, row{h, strings.Split(m, ">")})
		}
	}
	return out
}

type matrix struct {
	s           *stack
	relay       *relay
	out         string
	unavailable map[string]string

	mu      sync.Mutex
	results []caseResult
	covered bool
}

type caseResult struct {
	Row      string   `json:"row"`
	Case     string   `json:"case"`
	Result   string   `json:"result"`
	Attempts int      `json:"attempts"`
	Notes    []string `json:"notes,omitempty"`
	Evidence string   `json:"evidence"`
}

var (
	matrixOnce sync.Once
	theMatrix  *matrix
	matrixErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if os.Getenv("PADDOCK_E2E_MATRIX") == "1" {
		if err := theMatrix.finish(os.Getenv("GITHUB_STEP_SUMMARY")); err != nil {
			fmt.Fprintln(os.Stderr, "e2e-matrix:", err)
			code = 1
		}
	}
	os.Exit(code)
}

func (m *matrix) finish(path string) error {
	if m == nil || len(m.results) == 0 {
		return fmt.Errorf("no matrix cases ran")
	}
	var summary strings.Builder
	summary.WriteString("## Live vendor matrix\n\n")
	var failed, unverified int
	for _, res := range m.results {
		switch res.Result {
		case "unverified":
			if len(res.Notes) == 0 {
				return fmt.Errorf("unverified %s/%s lacks a reason", res.Row, res.Case)
			}
			unverified++
			fmt.Fprintf(&summary, "- **UNVERIFIED** `%s` %s — %s\n", res.Row, res.Case, res.Notes[len(res.Notes)-1])
		case "fail":
			failed++
			fmt.Fprintf(&summary, "- **FAILED** `%s` %s\n", res.Row, res.Case)
		case "pass":
			fmt.Fprintf(&summary, "- Passed `%s` %s\n", res.Row, res.Case)
		default:
			return fmt.Errorf("unexpected result %q", res.Result)
		}
	}
	if path != "" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("open matrix summary: %w", err)
		}
		_, err = f.WriteString(summary.String())
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("write matrix summary: %w", err)
		}
	}
	if failed != 0 || unverified != 0 {
		return fmt.Errorf("matrix cases: %d failed, %d unverified", failed, unverified)
	}
	if !m.covered {
		return fmt.Errorf("no passing case with a successful live model call")
	}
	return nil
}

func setupMatrix(t *testing.T) *matrix {
	t.Helper()
	if os.Getenv("PADDOCK_E2E_MATRIX") != "1" {
		t.Skip("the cross-protocol smoke matrix spends real money; run scripts/e2e-matrix.sh")
	}
	s := setup(t)
	matrixOnce.Do(func() {
		endpoint, err := url.Parse(os.Getenv("PADDOCK_E2E_MATRIX_ENDPOINT"))
		if err != nil || endpoint.Host == "" {
			matrixErr = fmt.Errorf("PADDOCK_E2E_MATRIX_ENDPOINT: %q", os.Getenv("PADDOCK_E2E_MATRIX_ENDPOINT"))
			return
		}
		vendors := map[string]*url.URL{}
		for vendor, env := range map[string]string{"anthropic": "PADDOCK_E2E_MATRIX_ANTHROPIC_URL", "openai": "PADDOCK_E2E_MATRIX_OPENAI_URL", "gemini": "PADDOCK_E2E_MATRIX_GEMINI_URL"} {
			u, err := url.Parse(os.Getenv(env))
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				matrixErr = fmt.Errorf("%s: expected a vendor origin", env)
				return
			}
			vendors[vendor] = u
		}
		out := os.Getenv("PADDOCK_E2E_MATRIX_OUT")
		if out == "" {
			matrixErr = fmt.Errorf("set PADDOCK_E2E_MATRIX_OUT")
			return
		}
		r, err := startRelay(os.Getenv("PADDOCK_E2E_MATRIX_RELAY"), out, endpoint, vendors)
		if err != nil {
			matrixErr = err
			return
		}
		theMatrix = &matrix{s: s, relay: r, out: out, unavailable: map[string]string{}}
	})
	if matrixErr != nil {
		t.Fatal(matrixErr)
	}
	return theMatrix
}

func (m *matrix) record(t *testing.T, res caseResult, live bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.results = append(m.results, res)
	m.covered = m.covered || (res.Result == "pass" && live)
	b, err := json.MarshalIndent(m.results, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(m.out, "results.json"), b, 0o644)
	}
	if err != nil {
		t.Errorf("record results: %v", err)
	}
}

func selected(env, name string) bool {
	v := os.Getenv(env)
	if v == "" {
		return true
	}
	return slices.Contains(strings.Split(v, ","), name)
}

type rowRun struct {
	m   *matrix
	row row
}

type matrixCase struct {
	name string
	fn   func(c *caseRun)
}

type caseRun struct {
	*rowRun
	t      *attemptT
	l      *agentLog
	name   string
	label  string
	mark   int
	model  string
	outage *exchange
	notes  []string
	effort *paddock.LayerConfigInputEffort
}

func (c *caseRun) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	c.notes = append(c.notes, s)
	c.t.Log(s)
}

// premise ends the attempt when the model did not take the path the case
// exercises; what completes "the model did not ...".
func (c *caseRun) premise(ok bool, what string) {
	if ok {
		return
	}
	c.t.missed = what
	c.t.Logf("the model did not %s", what)
	runtime.Goexit()
}

func TestCrossProtocolHarnessVersions(t *testing.T) {
	m := setupMatrix(t)
	l := createAgent(t, m.s, "versions", nil)
	var pinned map[string]string
	if err := json.Unmarshal(root.HarnessVersions, &pinned); err != nil {
		t.Fatal(err)
	}
	for cli, want := range pinned {
		res, err := l.c.Agent(l.id).Exec.Run(ctxFor(t, callTimeout), paddock.ExecRequest{Command: []string{"bash", "-lc", cli + " --version"},
			Env: map[string]string{"PI_OFFLINE": "1", "PI_SKIP_VERSION_CHECK": "1"}})
		if err != nil {
			t.Fatalf("%s --version: %v", cli, err)
		}
		got := strings.TrimSpace(res.Stdout + res.Stderr)
		if !slices.Contains(strings.Fields(got), want) {
			t.Errorf("%s --version in a sandbox: %q, want %s", cli, got, want)
		}
		t.Logf("%s --version: %s", cli, got)
	}
}

func TestCrossProtocolMatrix(t *testing.T) {
	m := setupMatrix(t)
	rows := matrixRows
	if v := os.Getenv("PADDOCK_E2E_MATRIX_ROWS"); v != "" {
		rows = parseRows(v)
	}
	for _, rw := range rows {
		t.Run(rw.name(), func(t *testing.T) {
			r := &rowRun{m: m, row: rw}
			r.run(t, r.cases())
		})
	}
}

func TestCrossProtocolSwitch(t *testing.T) {
	m := setupMatrix(t)
	rows := switchRows
	if v := os.Getenv("PADDOCK_E2E_MATRIX_SWITCH_ROWS"); v != "" {
		rows = parseRows(v)
	}
	for _, rw := range rows {
		t.Run(rw.name(), func(t *testing.T) {
			r := &rowRun{m: m, row: rw}
			r.run(t, []matrixCase{{"switch", (*caseRun).modelSwitch}})
		})
	}
}

func (r *rowRun) cases() []matrixCase {
	h, model := r.row.harness, r.row.model()
	cs := []matrixCase{{"coding", (*caseRun).coding}, {"parallel", (*caseRun).parallel}}
	if h != "pi" {
		cs = append(cs, matrixCase{"subagent", (*caseRun).subagent})
	}
	if h == "claude-code" {
		cs = append(cs, matrixCase{"image", (*caseRun).image})
	}
	if h == "codex" && vendorOf(model) == "anthropic" {
		cs = append(cs, matrixCase{"long-output", (*caseRun).longOutput}, matrixCase{"reasoning", (*caseRun).reasoning})
	}
	if translated(h, model) {
		on429 := (*caseRun).retry429
		if differs(noRetryOn429, h, model) {
			on429 = (*caseRun).fail429
		}
		cs = append(cs, matrixCase{"retry-429", on429}, matrixCase{"error-400", (*caseRun).error400})
	}
	return cs
}

func (r *rowRun) run(t *testing.T, cases []matrixCase) {
	for _, mc := range cases {
		if !selected("PADDOCK_E2E_MATRIX_CASES", mc.name) {
			continue
		}
		t.Run(mc.name, func(t *testing.T) { r.runCase(t, mc) })
	}
}

const (
	premiseAttempts = 3
	vendorPause     = 5 * time.Minute
)

type step int

const (
	stepPass step = iota
	stepFail
	stepRetry
	stepPause
	stepUnverified
)

func verdict(o outcome, misses int, paused *exchange) (step, string) {
	switch {
	case len(o.fidelity) > 0:
		return stepFail, strings.Join(o.fidelity, "\n")
	case len(o.failures) > 0:
		return stepFail, strings.Join(o.failures, "\n")
	case o.outage != nil:
		v := o.outage
		why := fmt.Sprintf("%s/%s HTTP %d (relay call %d, turn model_unavailable)", v.Vendor, v.Model, v.Status, v.Seq)
		if o.missed != "" {
			return stepFail, o.missed
		}
		if paused == nil {
			return stepPause, why
		}
		if paused.Vendor != v.Vendor || paused.Model != v.Model {
			return stepFail, "different model unavailable on retry: " + why
		}
		return stepUnverified, fmt.Sprintf("%s after %s (first HTTP %d, call %d)", why, vendorPause, paused.Status, paused.Seq)
	case o.missed == "":
		return stepPass, ""
	case misses+1 < premiseAttempts:
		return stepRetry, o.missed
	}
	return stepFail, fmt.Sprintf("in %d attempts the model did not %s", premiseAttempts, o.missed)
}

type outcome struct {
	fidelity []string
	failures []string
	missed   string
	outage   *exchange
	live     bool
}

func (r *rowRun) runCase(t *testing.T, mc matrixCase) {
	base := r.row.name() + "/" + mc.name
	res := caseResult{Row: r.row.name(), Case: mc.name, Result: "fail", Evidence: filepath.Join(r.m.out, fileSafe(base)+"_*")}
	var live bool
	defer func() { r.m.record(t, res, live) }()
	unverified := func(why string) {
		if mc.name == "coding" && r.row.checksLowEffort() {
			why += "; effort low unverified"
		}
		res.Result = "unverified"
		res.Notes = append(res.Notes, why)
		t.Skip("UNVERIFIED: " + why)
	}
	for _, model := range r.row.models {
		if why := r.m.unavailable[model]; why != "" {
			unverified("circuit open: " + why)
		}
	}
	misses := 0
	var paused *exchange
	for {
		res.Attempts++
		c, o := r.attempt(t, mc, res.Attempts)
		res.Notes = append(res.Notes, c.notes...)
		s, why := verdict(o, misses, paused)
		switch s {
		case stepPass:
			live = o.live
			res.Result = "pass"
			return
		case stepFail:
			res.Notes = append(res.Notes, why)
			t.Fatal(why)
		case stepUnverified:
			r.m.unavailable[o.outage.Model] = why
			unverified(why)
		case stepPause:
			paused = o.outage
			t.Logf("attempt %d: %s; pausing %s", res.Attempts, why, vendorPause)
			time.Sleep(vendorPause)
		case stepRetry:
			misses++
			t.Logf("attempt %d: the model did not %s; trying again", res.Attempts, why)
		}
	}
}

func (r *rowRun) attempt(t *testing.T, mc matrixCase, n int) (*caseRun, outcome) {
	at := &attemptT{TB: t}
	label := fmt.Sprintf("%s/%s/%d", r.row.name(), mc.name, n)
	r.m.relay.reset()
	c := &caseRun{rowRun: r, t: at, name: mc.name, label: label, model: r.row.model(), mark: r.m.relay.setLabel(label)}
	at.do(func() {
		c.l = createAgent(at, r.m.s, label, nil)
		mc.fn(c)
	})
	c.settle()
	if c.l != nil {
		at.do(c.checkUsage)
	}
	if check := recordChecks[mc.name]; check != nil {
		for _, f := range check(c.modelCalls()) {
			at.Error(f)
		}
	}
	return c, c.assess()
}

func (c *caseRun) assess() outcome {
	at := c.t
	o := outcome{outage: c.outage}
	vs := c.vendorCalls()
	o.fidelity = judge(append(c.harnessCalls(), vs...), c.row.harness)
	for _, f := range o.fidelity {
		at.Error(f)
	}
	var expectedRejection bool
	for _, e := range vs {
		if !slices.Contains(c.row.models, e.Model) || e.Vendor != vendorOf(e.Model) {
			at.Errorf("unexpected vendor call %d: %s/%s", e.Seq, e.Vendor, e.Model)
		}
		switch {
		case e.Injected == "" && e.Status/100 == 2:
			a := e.answer()
			o.live = o.live || (a.done && a.errType == "" && a.errMsg == "" && !countsTokens(e.Path))
		case e.Injected == "400" && e.Status == 400 && c.name == "error-400":
		case e.Injected == "429" && e.Status == 429 && c.name == "retry-429":
			expectedRejection = differs(noRetryOn429, c.row.harness, e.Model)
		case (e.Injected == "" || e.Injected == injectedBreaker) && availabilityError(e):
		default:
			at.Errorf("unexpected vendor response %d: %s HTTP %d (injected %q)", e.Seq, e.Vendor, e.Status, e.Injected)
		}
	}
	if !o.live && !expectedRejection && o.outage == nil && !at.Failed() {
		at.Error("no successful live model call")
	}
	at.cleanup()
	at.mu.Lock()
	o.failures, o.missed = slices.Clone(at.errs), at.missed
	at.mu.Unlock()
	return o
}

// attemptT is the testing.TB of one attempt: its failures are judged by
// verdict instead of failing the case, and its cleanups run when it ends.
type attemptT struct {
	testing.TB
	mu       sync.Mutex
	errs     []string
	missed   string
	cleanups []func()
}

func (a *attemptT) do(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

func (a *attemptT) cleanup() {
	for i := len(a.cleanups) - 1; i >= 0; i-- {
		a.cleanups[i]()
	}
	a.cleanups = nil
}

func (a *attemptT) Helper() {}

func (a *attemptT) Error(args ...any) {
	s := fmt.Sprint(args...)
	a.mu.Lock()
	a.errs = append(a.errs, s)
	a.mu.Unlock()
	a.TB.Log(s)
}

func (a *attemptT) Errorf(format string, args ...any) { a.Error(fmt.Sprintf(format, args...)) }

func (a *attemptT) Fatal(args ...any) {
	a.Error(args...)
	runtime.Goexit()
}

func (a *attemptT) Fatalf(format string, args ...any) {
	a.Errorf(format, args...)
	runtime.Goexit()
}

func (a *attemptT) Fail() { a.Error("failed") }

func (a *attemptT) FailNow() { a.Fatal("failed") }

func (a *attemptT) Failed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.errs) > 0
}

func (a *attemptT) Skip(args ...any) { a.Fatal(args...) }

func (a *attemptT) Skipf(format string, args ...any) { a.Fatalf(format, args...) }

func (a *attemptT) SkipNow() { a.FailNow() }

func (a *attemptT) Cleanup(f func()) { a.cleanups = append(a.cleanups, f) }

func (c *caseRun) settle() {
	deadline := time.Now().Add(90 * time.Second)
	for !c.m.relay.quietFor(5*time.Second) && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
}

func (c *caseRun) session(cwd string, files map[string]string) string {
	c.t.Helper()
	if code, out := c.exec(".", "mkdir -p "+cwd); code != 0 {
		c.t.Fatalf("mkdir %s: %s", cwd, out)
	}
	for name, body := range files {
		if _, err := c.l.c.Agent(c.l.id).Files.Write(ctxFor(c.t, callTimeout), cwd+"/"+name, strings.NewReader(body)); err != nil {
			c.t.Fatalf("write %s: %v", name, err)
		}
	}
	cfg := &paddock.LayerConfigInput{Model: paddock.Ptr(c.row.model()), Effort: c.effort, PermissionMode: paddock.Ptr(paddock.LayerConfigInputPermissionModeBypass)}
	if c.row.harness == "claude-code" {
		cfg.SmallModel = paddock.Ptr(c.row.model())
	}
	res, err := c.l.c.Agent(c.l.id).Sessions.Create(ctxFor(c.t, callTimeout), paddock.CreateSessionRequest{
		Harness: paddock.Ptr(c.row.harness), Cwd: paddock.Ptr(cwd), Config: cfg})
	if err != nil {
		c.t.Fatalf("create a %s session on %s: %v", c.row.harness, c.row.model(), err)
	}
	return res.Session.ID
}

func (c *caseRun) turn(session, text string) string {
	c.t.Helper()
	mark := c.m.relay.position()
	r := c.l.send(sessionTarget{ID: &session}, text)
	turn := c.l.turnOf(r.MessageID, 0)
	c.requireCompleted(turn, mark)
	c.finalText(turn)
	return turn
}

func (c *caseRun) requireCompleted(turn string, mark int) {
	e, d := c.l.ended(turn, turnTimeout)
	if d.Outcome == paddock.SessionTurnEndedDataOutcomeCompleted {
		return
	}
	if d.Outcome == paddock.SessionTurnEndedDataOutcomeFailed && deref(d.Reason) == string(paddock.ErrorTypeModelUnavailable) && e.SessionID != nil {
		c.outage = matchingOutage(c.harnessCalls(), c.modelCalls(), c.row.harness, c.model, *e.SessionID, mark)
		if c.outage != nil {
			runtime.Goexit()
		}
	}
	c.t.Fatalf("turn %s ended %s (reason %s, error %s)", turn, d.Outcome, deref(d.Reason), said(d.Error))
}

func matchingOutage(hs, vs []*exchange, harness, model, session string, mark int) *exchange {
	var last *exchange
	for _, v := range vs {
		if v.Seq > mark && v.Injected != injectedBreaker && (last == nil || v.Seq > last.Seq) {
			last = v
		}
	}
	if last == nil || last.Leg != legVendor || last.Cancelled || last.Injected != "" || countsTokens(last.Path) {
		return nil
	}
	if last.Model != model || last.Vendor != vendorOf(model) || !availabilityError(last) {
		return nil
	}
	pairs, _ := pairCalls(hs, vs, harness)
	for _, pair := range pairs {
		h := pair[0]
		if pair[1] == last && h.Seq > mark && h.Session == session && !h.Cancelled && h.Status == last.Status {
			return last
		}
	}
	return nil
}

func (c *caseRun) finalText(turn string) {
	if c.row.harness != "claude-code" {
		return
	}
	e := c.l.wait("session.run.ended of "+turn, 0, time.Minute, inTurn(paddock.EventTypeSessionRunEnded, turn))
	d := decode[paddock.SessionRunEndedData](c.l, e)
	if d.Text == nil || strings.TrimSpace(*d.Text) == "" {
		c.t.Errorf("session.run.ended of turn %s (event %d) has no text", turn, e.Seq)
	}
}

func (c *caseRun) exec(cwd string, cmd string) (int, string) {
	c.t.Helper()
	res, err := c.l.c.Agent(c.l.id).Exec.Run(ctxFor(c.t, callTimeout), paddock.ExecRequest{Command: []string{"bash", "-lc", cmd}, Cwd: paddock.Ptr(cwd)})
	if err != nil {
		c.t.Fatalf("exec %q: %v", cmd, err)
	}
	code := -1
	if res.ExitCode != nil {
		code = int(*res.ExitCode)
	}
	return code, res.Stdout + res.Stderr
}

func (c *caseRun) calls(leg string) []*exchange {
	if !c.m.relay.recorded(callTimeout) {
		c.t.Errorf("the relay still has calls in flight after %s", callTimeout)
	}
	var out []*exchange
	for _, e := range c.m.relay.since(c.mark, leg) {
		if e.Label == c.label {
			out = append(out, e)
		}
	}
	return out
}

func (c *caseRun) vendorCalls() []*exchange { return c.calls(legVendor) }

func (c *caseRun) harnessCalls() []*exchange { return c.calls(legHarness) }

func (c *caseRun) modelCalls() []*exchange {
	var out []*exchange
	for _, e := range c.vendorCalls() {
		if !countsTokens(e.Path) {
			out = append(out, e)
		}
	}
	return out
}

func (c *caseRun) checkUsage() {
	calls := c.modelCalls()
	type perModel struct {
		requests int64
		tokens   tokens
	}
	want := map[string]*perModel{}
	for _, e := range calls {
		p := want[e.Model]
		if p == nil {
			p = &perModel{}
			want[e.Model] = p
		}
		p.requests++
		p.tokens.add(e.answer().usage)
	}
	var total int64
	for _, p := range want {
		total += p.requests
	}
	deadline := time.Now().Add(90 * time.Second)
	var got *paddock.UsageRows
	for {
		u, err := c.l.c.Agent(c.l.id).Usage(ctxFor(c.t, callTimeout), paddock.UsageQuery{Group: []paddock.UsageGroup{paddock.UsageGroupModel}})
		if err == nil {
			got = u
			var requests int64
			for _, r := range u.Rows {
				requests += r.Requests
			}
			if requests >= total {
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if got == nil {
		c.t.Errorf("usage: none read")
		return
	}
	recorded := map[string]*perModel{}
	for _, r := range got.Rows {
		if r.Model != nil {
			recorded[*r.Model] = &perModel{r.Requests, tokens{Input: r.Usage.InputTokens, Output: r.Usage.OutputTokens, CacheRead: r.Usage.CacheReadTokens, CacheWrite: r.Usage.CacheWriteTokens}}
		}
	}
	for model, w := range want {
		c.note("usage %s: %d calls, %+v", model, w.requests, w.tokens)
		g := recorded[model]
		if g == nil {
			g = &perModel{}
		}
		if g.requests != w.requests || g.tokens != w.tokens {
			c.t.Errorf("usage %s: recorded %d calls %+v, the vendor reported %d calls %+v", model, g.requests, g.tokens, w.requests, w.tokens)
		}
	}
	for model, g := range recorded {
		if want[model] == nil {
			c.t.Errorf("usage %s: recorded %d calls %+v the relay never forwarded", model, g.requests, g.tokens)
		}
	}
}

func hitRate(t tokens) (float64, bool) {
	in := t.Input + t.CacheRead + t.CacheWrite
	if in == 0 {
		return 0, false
	}
	return float64(t.CacheRead) / float64(in), true
}

const inventoryPy = `def total_value(items):
    """The value of the stock: each item's price times its quantity."""
    return sum(item["price"] for item in items)


def restock(items, name, quantity):
    for item in items:
        if item["name"] == name:
            item["quantity"] += quantity
            return item
    raise KeyError(name)
`

const inventoryTestPy = `import unittest

from inventory import restock, total_value

ITEMS = [
    {"name": "bolt", "price": 0.25, "quantity": 40},
    {"name": "nut", "price": 0.1, "quantity": 100},
    {"name": "gear", "price": 4.0, "quantity": 3},
]


class InventoryTest(unittest.TestCase):
    def test_total_value(self):
        self.assertAlmostEqual(total_value(ITEMS), 32.0)

    def test_restock(self):
        items = [dict(i) for i in ITEMS]
        self.assertEqual(restock(items, "gear", 2)["quantity"], 5)

    def test_restock_unknown(self):
        with self.assertRaises(KeyError):
            restock([], "gear", 1)


if __name__ == "__main__":
    unittest.main()
`

const hiddenCheck = `python3 - <<'EOF'
import inventory as i
items = [{"name": "a", "price": 2.0, "quantity": 2}, {"name": "b", "price": 1.0, "quantity": 5}, {"name": "c", "price": 1.0, "quantity": 1}]
assert abs(i.total_value(items) - 10.0) < 1e-9, i.total_value(items)
assert i.cheapest(items) == "b", i.cheapest(items)
assert i.cheapest([]) is None
print("hidden checks pass")
EOF`

func (c *caseRun) coding() {
	cc := c.row.harness == "claude-code"
	ses := c.session("coding", map[string]string{"inventory.py": inventoryPy, "test_inventory.py": inventoryTestPy})
	if cc {
		if code, out := c.exec("coding", "git init -q && git config user.name e2e && git config user.email e2e@paddock.invalid && git add -A && git commit -qm seed"); code != 0 {
			c.t.Fatalf("git init: %s", out)
		}
	}
	c.turn(ses, "In the current directory, read inventory.py and test_inventory.py, run `python3 -m unittest -q`, and fix the bug in inventory.py so that every test passes. Do not change the tests. Reply with one short sentence when the tests pass.")
	code, out := c.exec("coding", "python3 -m unittest -q 2>&1")
	c.premise(code == 0, "fix the bug in the first turn:\n"+out)
	if c.row.checksLowEffort() {
		checkLowEffort(c.l, ses, c.row.harness, c.row.model(), "")
	}
	second := "Now add a function cheapest(items) to inventory.py that returns the name of the item with the lowest unit price, the first such item on a tie, and None when there are no items. Add tests for it to test_inventory.py and run `python3 -m unittest -q` until every test passes."
	if cc {
		second += " Then commit all your changes with git, with the message 'Add cheapest'."
	}
	c.turn(ses, second+" Reply with one short sentence.")
	code, out = c.exec("coding", "python3 -m unittest -q 2>&1 && "+hiddenCheck)
	c.premise(code == 0, "add cheapest in the second turn:\n"+out)
	if cc {
		code, out := c.exec("coding", "git log --format=%s")
		c.premise(code == 0 && strings.Contains(strings.ToLower(out), "cheapest"), "commit cheapest: "+out)
	}
	c.settle()
	calls := c.modelCalls()
	c.note("%d vendor calls, %d harness calls", len(calls), len(c.harnessCalls()))
	if vendorOf(c.row.model()) == "gemini" {
		replayed, _ := signatureReplays(calls)
		c.note("Gemini's signed calls went back %d times", replayed)
		c.premise(replayed > 0, "send back a call Gemini signed")
	}
	if c.row.harness == "codex" && vendorOf(c.row.model()) == "anthropic" {
		var sum tokens
		for _, e := range calls {
			sum.add(e.answer().usage)
		}
		rate, _ := hitRate(sum)
		c.note("cache hit: %.1f%% of %d input tokens", 100*rate, sum.Input+sum.CacheRead+sum.CacheWrite)
		if rate < 0.7 {
			c.t.Errorf("Codex on Claude read %.1f%% of the coding case's input from the cache, want about 85%%", 100*rate)
		}
	}
}

func (c *caseRun) reasoning() {
	c.effort = paddock.Ptr(paddock.LayerConfigInputEffortHigh)
	ses := c.session("reasoning", nil)
	turn := c.turn(ses, "A train leaves at 09:47 and arrives at 13:12 the same day. How long is the trip? Work it out step by step, then reply with only the duration as H:MM.")
	for _, e := range c.modelCalls() {
		c.note("the vendor request %d asks for thinking %s, output_config %s; its answer holds %d characters of thinking", e.Seq, gjson.GetBytes(e.reqBody, "thinking").Raw, gjson.GetBytes(e.reqBody, "output_config").Raw, len(e.answer().reasoning))
	}
	for _, e := range c.l.all(is(paddock.EventTypeSessionConfigApplied, ses)) {
		if refused, _ := applied(c.l, e, "effort"); refused != nil {
			c.note("the session's effort high was refused: %s", *refused)
		}
	}
	c.note("the session has %d reasoning messages", len(c.l.messages(turn, paddock.MessageKindAssistantReason)))
	reply := c.l.reply(turn)
	c.premise(strings.Contains(reply, "3:25"), fmt.Sprintf("reply 3:25: %q", truncate(reply, 200)))
}

func (c *caseRun) parallel() {
	ses := c.session("parallel", map[string]string{"alpha.txt": "ALPHA-7\n", "beta.txt": "BETA-3\n", "gamma.txt": "GAMMA-5\n"})
	turn := c.turn(ses, "Read the three files alpha.txt, beta.txt and gamma.txt in the current directory with three separate tool calls, one per file, issued together in a single response as parallel tool calls, not one after another. Then reply with only the three words they contain, separated by spaces.")
	most := 0
	for _, e := range c.modelCalls() {
		most = max(most, len(e.answer().calls))
	}
	c.note("the most tool calls in one of the vendor's answers: %d", most)
	c.premise(most >= 2, "make several tool calls in one answer")
	reply := c.l.reply(turn)
	for _, w := range []string{"ALPHA-7", "BETA-3", "GAMMA-5"} {
		c.premise(strings.Contains(reply, w), fmt.Sprintf("reply %s: %q", w, truncate(reply, 200)))
	}
}

func (c *caseRun) subagent() {
	ses := c.session("subagent", map[string]string{"label.txt": "OSPREY-42\n"})
	prompt := "Use the Agent tool exactly once, with subagent_type general-purpose, and have the subagent read the file label.txt in the current directory and tell you the word in it. Wait for it to finish, then reply with only that word."
	if c.row.harness == "codex" {
		prompt = "Spawn exactly one subagent with your spawn_agent tool and have it read the file label.txt in the current directory and tell you the word in it. Wait for the subagent to finish, then reply with only that word."
	}
	turn := c.turn(ses, prompt)
	threads := c.l.all(func(e paddock.Event) bool {
		return is(paddock.EventTypeSessionThreadStarted, ses)(e) && decode[paddock.SessionThreadStartedData](c.l, e).Kind == paddock.SessionThreadStartedDataKindSubagent
	})
	c.premise(len(threads) > 0, "start a subagent")
	child := deref(threads[0].ThreadID)
	ended := c.l.all(func(e paddock.Event) bool {
		return e.ThreadID != nil && *e.ThreadID == child && e.Type == paddock.EventTypeSessionTurnEnded
	})
	ok := false
	for _, e := range ended {
		if decode[paddock.SessionTurnEndedData](c.l, e).Outcome == paddock.SessionTurnEndedDataOutcomeCompleted {
			ok = true
		}
	}
	c.note("subagent thread %s: %d turns ended", child, len(ended))
	if !ok {
		c.t.Errorf("the subagent thread %s has no completed turn", child)
	}
	reply := c.l.reply(turn)
	c.premise(strings.Contains(reply, "OSPREY-42"), fmt.Sprintf("reply with the subagent's word: %q", truncate(reply, 200)))
}

func (c *caseRun) image() {
	ses := c.session("image", nil)
	r, err := c.l.c.Session(ses).Send(ctxFor(c.t, callTimeout), paddock.SessionMessage{Text: "What single color fills this image? Reply with only the color name.",
		Attachments: []paddock.AttachmentInput{{Name: "square.png", MediaType: "image/png", Data: square(c.t, color.RGBA{G: 200, A: 255}, 64)}}})
	if err != nil {
		c.t.Fatalf("send the image: %v", err)
	}
	turn := c.l.turnOf(r.MessageID, 0)
	c.requireCompleted(turn, c.mark)
	c.finalText(turn)
	reply := strings.ToLower(c.l.reply(turn))
	c.premise(strings.Contains(reply, "green"), fmt.Sprintf("name the green of the image: %q", reply))
}

func (c *caseRun) longOutput() {
	ses := c.session("long", nil)
	turn := c.turn(ses, "Without using any tool, reply with the 700 lines `row 1 of the long answer` through `row 700 of the long answer`, one per line, in order, every one of them written out, and nothing else.")
	most := int64(0)
	for _, e := range c.modelCalls() {
		if u := e.answer().usage; u.Output > most {
			most = u.Output
			c.note("the longest answer: %d output tokens, stop reason %s, requested max_tokens %s", u.Output, e.stopReason(), gjson.GetBytes(e.reqBody, "max_tokens").Raw)
		}
	}
	reply := c.l.reply(turn)
	c.premise(most > 4096 && strings.Contains(reply, "row 700 of the long answer"), fmt.Sprintf("write all 700 lines in one answer: %d output tokens, the reply ends %q", most, truncate(reply[max(0, len(reply)-200):], 200)))
}

func marker(kind string) string {
	b := make([]byte, 4)
	rand.Read(b)
	return "e2e-" + kind + "-" + hex.EncodeToString(b)
}

func vendorFault(vendor, model string, status int, mark string) (*fault, string) {
	h := http.Header{"Content-Type": {"application/json"}}
	var body, msg string
	switch {
	case vendor == "anthropic" && status == 429:
		h.Set("Retry-After", "2")
		h.Set("X-Should-Retry", "true")
		msg = "This request would exceed the rate limit for your organization of 50 requests per minute. For details, refer to: https://docs.claude.com/en/api/rate-limits. " + mark
		body = fmt.Sprintf(`{"type":"error","error":{"type":"rate_limit_error","message":%q},"request_id":"req_011e2e"}`, msg)
	case vendor == "anthropic":
		msg = "messages.0.content.0.text: " + mark + " is not a valid value"
		body = fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","message":%q},"request_id":"req_011e2e"}`, msg)
	case vendor == "openai" && status == 429:
		h.Set("X-Ratelimit-Limit-Requests", "500")
		h.Set("X-Ratelimit-Remaining-Requests", "0")
		h.Set("X-Ratelimit-Reset-Requests", "2s")
		msg = "Rate limit reached for " + model + " in organization org-e2e on requests per min (RPM): Limit 500, Used 500, Requested 1. Please try again in 2s. " + mark
		body = fmt.Sprintf(`{"error":{"message":%q,"type":"requests","param":null,"code":"rate_limit_exceeded"}}`, msg)
	case vendor == "openai":
		msg = "Invalid value for 'input': " + mark + "."
		body = fmt.Sprintf(`{"error":{"message":%q,"type":"invalid_request_error","param":"input","code":"invalid_value"}}`, msg)
	case status == 429:
		msg = "You exceeded your current quota, please check your plan and billing details. For more information on this error, head to: https://ai.google.dev/gemini-api/docs/rate-limits. " + mark + "\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_paid_tier_requests, limit: 50, model: " + model + "\nPlease retry in 1.5s."
		body = fmt.Sprintf(`{"error":{"code":429,"message":%q,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_paid_tier_requests","quotaId":"GenerateRequestsPerMinutePerProjectPerModel-PaidTier"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1.5s"}]}}`, msg)
	default:
		msg = "Invalid JSON payload received. " + mark
		body = fmt.Sprintf(`{"error":{"code":400,"message":%q,"status":"INVALID_ARGUMENT"}}`, msg)
	}
	return &fault{name: fmt.Sprint(status), vendor: vendor, model: model, status: status, header: h, body: body, left: 1}, msg
}

func (c *caseRun) shown(turn string) string {
	var b strings.Builder
	for _, e := range c.l.all(inTurn(paddock.EventTypeSessionErrorRaised, turn)) {
		d := decode[paddock.SessionErrorRaisedData](c.l, e)
		fmt.Fprintf(&b, "error %s (retrying %v): %s\n", d.Type, d.Retrying, d.Message)
	}
	for _, e := range c.l.all(inTurn(paddock.EventTypeSessionRunEnded, turn)) {
		fmt.Fprintf(&b, "run ended: %s\n", deref(decode[paddock.SessionRunEndedData](c.l, e).Text))
	}
	b.WriteString(c.l.reply(turn))
	return strings.TrimSpace(b.String())
}

func (c *caseRun) firstWith(status int) *exchange {
	for _, e := range c.harnessCalls() {
		if e.Status == status {
			return e
		}
	}
	return nil
}

func (c *caseRun) checkShown(shown, mark, msg string) {
	if !strings.Contains(shown, mark) {
		c.t.Errorf("the session does not show the vendor's text %q", msg)
	}
	for _, s := range internals {
		if strings.Contains(strings.ToLower(shown), s) {
			c.t.Errorf("the session shows %q", s)
		}
	}
}

func (c *caseRun) turnOn429(mark string) (string, string, *paddock.SessionTurnEndedData, *exchange) {
	f, msg := vendorFault(vendorOf(c.row.model()), c.row.model(), 429, mark)
	c.m.relay.arm(f)
	defer c.m.relay.disarm(f)
	ses := c.session("retry", nil)
	r := c.l.send(sessionTarget{ID: &ses}, "Reply with only the word: pong.")
	turn := c.l.turnOf(r.MessageID, 0)
	_, ended := c.l.ended(turn, turnTimeout)
	if left := c.m.relay.disarm(f); left != 0 {
		c.t.Fatalf("the harness never made a call the 429 applies to")
	}
	limited := c.firstWith(429)
	if limited == nil {
		c.t.Fatalf("the harness never received the 429")
	}
	return turn, msg, ended, limited
}

func (c *caseRun) retry429() {
	turn, _, ended, limited := c.turnOn429(marker("429"))
	retried := false
	for _, e := range c.harnessCalls() {
		if e.Seq > limited.Seq && e.Status == 200 {
			retried = true
		}
	}
	c.note("turn %s ended %s; the harness retried: %v; the session shows: %s", turn, ended.Outcome, retried, truncate(c.shown(turn), 600))
	c.requireCompleted(turn, limited.Seq)
	if !retried {
		c.t.Errorf("the harness did not retry after the 429")
	}
	c.finalText(turn)
	reply := strings.ToLower(c.l.reply(turn))
	c.premise(strings.Contains(reply, "pong"), fmt.Sprintf("reply pong after the retry: %q", reply))
}

func (c *caseRun) fail429() {
	mark := marker("429")
	turn, msg, ended, _ := c.turnOn429(mark)
	shown := c.shown(turn)
	c.note("turn %s ended %s (reason %s); the session shows: %s", turn, ended.Outcome, deref(ended.Reason), truncate(shown, 600))
	if ended.Outcome != paddock.SessionTurnEndedDataOutcomeFailed {
		c.t.Errorf("the turn ended %s; spec 811 section 9 says %s fails it on %s's 429", ended.Outcome, c.row.harness, vendorOf(c.row.model()))
	}
	c.checkShown(shown, mark, msg)
}

func (c *caseRun) error400() {
	vendor := vendorOf(c.row.model())
	mark := marker("400")
	f, msg := vendorFault(vendor, c.row.model(), 400, mark)
	f.left = 50
	c.m.relay.arm(f)
	defer c.m.relay.disarm(f)
	ses := c.session("error", nil)
	r := c.l.send(sessionTarget{ID: &ses}, "Reply with only the word: pong.")
	turn := c.l.turnOf(r.MessageID, 0)
	_, ended := c.l.ended(turn, turnTimeout)
	if left := c.m.relay.disarm(f); left == 50 {
		c.t.Fatalf("the harness never made a call the 400 applies to")
	}
	tries := 0
	for _, e := range c.harnessCalls() {
		if e.Status == 400 {
			tries++
		}
	}
	shown := c.shown(turn)
	c.note("the harness sent the call %d times while the vendor answered 400", tries)
	c.note("turn %s ended %s (reason %s); the session shows: %s", turn, ended.Outcome, deref(ended.Reason), truncate(shown, 600))
	if tries == 0 {
		c.t.Fatalf("the harness never received the 400")
	}
	c.checkShown(shown, mark, msg)
	next := c.turn(ses, "Reply with only the word: again.")
	reply := strings.ToLower(c.l.reply(next))
	c.premise(strings.Contains(reply, "again"), fmt.Sprintf("reply again after the 400: %q", reply))
}

func (c *caseRun) setModel(ses, model string) {
	c.t.Helper()
	after := lastSeq(c.l)
	if _, err := c.l.c.Session(ses).Config.Update(ctxFor(c.t, callTimeout), paddock.ConfigPatch{Model: paddock.Set(model)}); err != nil {
		c.t.Fatalf("switch to %s: %v", model, err)
	}
	ap := c.l.wait("config.applied model", after, turnTimeout, is(paddock.EventTypeSessionConfigApplied, ses))
	if refused, changed := applied(c.l, ap, "model"); !changed || refused != nil {
		c.t.Fatalf("switch to %s: %s", model, ap.Data)
	}
}

func (c *caseRun) modelSwitch() {
	models := c.row.models
	ses := c.session("switch", map[string]string{"notes.txt": ""})
	c.turn(ses, "Remember the codename KESTREL-81. Overwrite the file notes.txt in the current directory so that it holds exactly one line, `step 1`, using your tools. Reply with only: done.")
	var reply string
	for i, model := range models[1:] {
		c.setModel(ses, model)
		c.model = model
		c.note("switched to %s", model)
		step := i + 2
		text := fmt.Sprintf("Append the line `step %d` to notes.txt with your tools, then read the file with a tool to check it. Reply with only: done.", step)
		if i == len(models)-2 {
			text = fmt.Sprintf("Append the line `step %d` to notes.txt with your tools. Then reply with the codename I asked you to remember and the number of lines in notes.txt, as: CODENAME N.", step)
		}
		reply = c.l.reply(c.turn(ses, text))
	}
	want := ""
	for i := range models {
		want += fmt.Sprintf("step %d\n", i+1)
	}
	code, out := c.exec("switch", "cat notes.txt")
	c.premise(code == 0 && strings.TrimSpace(out) == strings.TrimSpace(want), fmt.Sprintf("write notes.txt as asked: %q, want %q", out, want))
	c.premise(strings.Contains(reply, "KESTREL-81") && strings.Contains(reply, fmt.Sprint(len(models))), fmt.Sprintf("recall the codename and count the lines after switching back: %q", truncate(reply, 200)))
}

// recordChecks are the checks of a case that read only the relay's record
// of the vendor calls. They run once the attempt's calls are all recorded,
// and TestCrossProtocolReplay runs them again on recorded evidence.
var recordChecks = map[string]func(calls []*exchange) []string{
	"reasoning":   askedThinking,
	"long-output": allowedLongOutput,
	"switch":      no400,
}

func askedThinking(calls []*exchange) []string {
	for _, e := range calls {
		if th := gjson.GetBytes(e.reqBody, "thinking"); th.Exists() && th.Get("type").String() != "disabled" {
			return nil
		}
	}
	return []string{fmt.Sprintf("the session asks for effort high, and none of the %d vendor requests asks Claude for thinking", len(calls))}
}

func allowedLongOutput(calls []*exchange) []string {
	var out []string
	for _, e := range calls {
		if limit := gjson.GetBytes(e.reqBody, "max_tokens").Int(); limit <= 4096 {
			out = append(out, fmt.Sprintf("the vendor request %d has max_tokens %d", e.Seq, limit))
		}
	}
	return out
}

func no400(calls []*exchange) []string {
	var out []string
	for _, e := range calls {
		if e.Status == 400 {
			out = append(out, fmt.Sprintf("%s answered 400 to %s: %s", e.Vendor, e.Model, truncate(e.respBody.String(), 400)))
		}
	}
	return out
}

func TestCrossProtocolVerdict(t *testing.T) {
	down := &exchange{Vendor: "gemini", Model: "gemini-4-hydrogen", Status: 503, Seq: 7}
	for _, tc := range []struct {
		name   string
		o      outcome
		misses int
		paused *exchange
		want   step
		why    string
	}{
		{"pass", outcome{}, 0, nil, stepPass, ""},
		{"fidelity fails at once", outcome{fidelity: []string{"text differs"}, failures: []string{"text differs"}, outage: down}, 0, nil, stepFail, "text differs"},
		{"fidelity fails on a missed premise", outcome{fidelity: []string{"text differs"}, missed: "make several tool calls in one answer"}, 0, nil, stepFail, "text differs"},
		{"a failure is paddock's", outcome{failures: []string{"the turn ended failed"}}, 0, nil, stepFail, "the turn ended failed"},
		{"a missed premise retries", outcome{missed: "make several tool calls in one answer"}, 0, nil, stepRetry, "make several tool calls in one answer"},
		{"the second miss retries", outcome{missed: "start a subagent"}, 1, nil, stepRetry, "start a subagent"},
		{"the third miss fails", outcome{missed: "start a subagent"}, 2, nil, stepFail, "in 3 attempts the model did not start a subagent"},
		{"outage pauses", outcome{outage: down}, 0, nil, stepPause, "gemini/gemini-4-hydrogen HTTP 503 (relay call 7, turn model_unavailable)"},
		{"same outage after pause", outcome{outage: down}, 0, down, stepUnverified, "gemini/gemini-4-hydrogen HTTP 503 (relay call 7, turn model_unavailable) after 5m0s (first HTTP 503, call 7)"},
		{"different vendor", outcome{outage: down}, 0, &exchange{Vendor: "openai"}, stepFail, "different model unavailable on retry: gemini/gemini-4-hydrogen HTTP 503 (relay call 7, turn model_unavailable)"},
		{"same vendor, different model", outcome{outage: down}, 0, &exchange{Vendor: "gemini", Model: "gemini-4-carbon"}, stepFail, "different model unavailable on retry: gemini/gemini-4-hydrogen HTTP 503 (relay call 7, turn model_unavailable)"},
		{"usage failure with outage", outcome{outage: down, failures: []string{"usage differs"}}, 0, down, stepFail, "usage differs"},
		{"premise with outage", outcome{outage: down, missed: "start a subagent"}, 2, down, stepFail, "start a subagent"},
		{"recovery", outcome{}, 0, down, stepPass, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, why := verdict(tc.o, tc.misses, tc.paused)
			if got != tc.want || why != tc.why {
				t.Errorf("verdict: %d %q, want %d %q", got, why, tc.want, tc.why)
			}
		})
	}
}

func TestCrossProtocolAvailability(t *testing.T) {
	const body = `{"error":{"type":"service_unavailable","message":"Unavailable"}}`
	const model = "claude-sonnet-5-5"
	response := func(status int, body string) func(h, v *exchange) {
		return func(h, v *exchange) {
			for _, e := range []*exchange{h, v} {
				e.Status = status
				e.respBody.Reset()
				e.respBody.WriteString(body)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(h, v *exchange)
		want   step
	}{
		{"real 503", func(h, v *exchange) {}, stepPause},
		{"overload", response(529, `{"error":{"type":"overloaded_error","message":"Overloaded"}}`), stepPause},
		{"overload code", response(503, `{"error":{"type":"server_error","code":"server_overloaded"}}`), stepPause},
		{"relay pool exhausted", response(503, `{"error":{"type":"api_error","message":"No available accounts: no available accounts"}}`), stepFail},
		{"message alone", response(503, `{"error":{"type":"server_error","message":"Service temporarily unavailable."}}`), stepFail},
		{"conflicting code", response(503, `{"error":{"type":"service_unavailable","code":"invalid_api_key"}}`), stepFail},
		{"breaker alone", func(h, v *exchange) { v.Injected = injectedBreaker }, stepFail},
		{"transport", func(h, v *exchange) { v.Injected = injectedUnreachable }, stepFail},
		{"injected", func(h, v *exchange) { v.Injected = "503" }, stepFail},
		{"token count", func(h, v *exchange) { h.Path, v.Path = "/v1/messages/count_tokens", "/v1/messages/count_tokens" }, stepFail},
		{"wrong session", func(h, v *exchange) { h.Session = "other" }, stepFail},
		{"cancelled", func(h, v *exchange) { h.Cancelled = true }, stepFail},
		{"wrong model", func(h, v *exchange) { h.Model, v.Model = "other", "other" }, stepFail},
		{"previous turn", func(h, v *exchange) { h.Seq = 1 }, stepFail},
		{"fidelity", func(h, v *exchange) { h.respBody.WriteString("!") }, stepFail},
		{"unknown 503", func(h, v *exchange) { h.respBody.Reset(); v.respBody.Reset() }, stepFail},
		{"authentication", func(h, v *exchange) { h.Status, v.Status = 401, 401 }, stepFail},
		{"model configuration", func(h, v *exchange) { h.Status, v.Status = 404, 404 }, stepFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &exchange{Leg: legHarness, Session: "s", Seq: 2, Model: model, Status: 503, Path: "/v1/messages"}
			v := &exchange{Leg: legVendor, Vendor: "anthropic", Seq: 3, Model: model, Status: 503, Path: h.Path}
			h.respBody.WriteString(body)
			v.respBody.WriteString(body)
			tc.change(h, v)
			o := replayTurn(t, []*exchange{h, v}, "model_unavailable")
			if got, why := verdict(o, 0, nil); got != tc.want {
				t.Fatalf("got step %d (%s), want %d", got, why, tc.want)
			}
			if tc.want != stepPause {
				return
			}
			for _, reason := range []string{"auth_failed", "harness_failed", "unknown"} {
				if got, _ := verdict(replayTurn(t, []*exchange{h, v}, reason), 0, v); got != stepFail {
					t.Errorf("503 masked %s", reason)
				}
			}
			for _, status := range []int{400, 401, 403, 404, 429, 500, 502} {
				early := &exchange{Leg: legHarness, Session: "s", Seq: 0, Model: model, Status: status, Path: h.Path}
				errCall := &exchange{Leg: legVendor, Vendor: "anthropic", Seq: 1, Model: model, Status: status, Path: h.Path}
				mixed := replayTurn(t, []*exchange{early, errCall, h, v}, "model_unavailable")
				if got, _ := verdict(mixed, 0, v); got != stepFail || mixed.outage == nil || len(mixed.fidelity) != 0 {
					t.Fatalf("mixed HTTP %d and outage: %+v", status, mixed)
				}
			}
		})
	}
}

func replayTurn(t *testing.T, calls []*exchange, reason string) outcome {
	at := &attemptT{TB: t}
	m := &matrix{relay: &relay{seq: len(calls), exchanges: calls}}
	e := paddock.Event{Type: paddock.EventTypeSessionTurnEnded, Seq: 1, SessionID: paddock.Ptr("s"), TurnID: paddock.Ptr("t"), Data: json.RawMessage(fmt.Sprintf(`{"outcome":"failed","reason":%q}`, reason))}
	c := &caseRun{rowRun: &rowRun{m: m, row: matrixRows[0]}, model: matrixRows[0].model(), t: at, l: &agentLog{t: at, events: []paddock.Event{e}}, mark: -1}
	at.do(func() { c.requireCompleted("t", 1) })
	return c.assess()
}

func TestCrossProtocolInjectedOnly(t *testing.T) {
	const model = "gemini-4-hydrogen"
	h := &exchange{Leg: legHarness, Seq: 1, Model: model, Status: 429, Path: "/v1/responses"}
	v := &exchange{Leg: legVendor, Seq: 2, Model: model, Status: 429, Vendor: "gemini", Injected: "429"}
	h.respBody.WriteString(`{"error":{"type":"rate_limit_error","message":"limited"}}`)
	v.respBody.WriteString(`{"error":{"status":"RESOURCE_EXHAUSTED","message":"limited"}}`)
	m := &matrix{relay: &relay{seq: 2, exchanges: []*exchange{h, v}}}
	for harness, want := range map[string]step{"codex": stepFail, "pi": stepPass} {
		r := &rowRun{m: m, row: row{harness, []string{model}}}
		c := &caseRun{rowRun: r, t: &attemptT{TB: t}, name: "retry-429", model: model}
		o := c.assess()
		if got, why := verdict(o, 0, nil); got != want || o.live || len(o.fidelity) != 0 {
			t.Errorf("%s after only an injected 429: step %d, %s, want %d", harness, got, why, want)
		}
	}
}

func TestCrossProtocolLiveCall(t *testing.T) {
	const model = "gpt-5.5"
	const item = `data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"hi"}]}}` + "\n\n"
	const completed = `data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	const failed = `data: {"type":"response.failed","response":{"error":{"code":"server_error","message":"no"}}}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		cancelled  bool
		want       step
	}{
		{"read to the end", item + completed, false, stepPass},
		{"closed after the answer", item + completed, true, stepPass},
		{"closed within the answer", item, true, stepFail},
		{"cut short by the vendor", item, false, stepFail},
		{"failed", item + failed, true, stepFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := map[string]string{"Content-Type": "text/event-stream"}
			h := &exchange{Leg: legHarness, Seq: 1, Model: model, Status: 200, Path: "/v1/responses", ResponseHeaders: sse}
			v := &exchange{Leg: legVendor, Vendor: "openai", Seq: 2, Model: model, Status: 200, Path: h.Path, ResponseHeaders: sse, Cancelled: tc.cancelled}
			h.respBody.WriteString(tc.body)
			v.respBody.WriteString(tc.body)
			m := &matrix{relay: &relay{seq: 2, exchanges: []*exchange{h, v}}}
			c := &caseRun{rowRun: &rowRun{m: m, row: row{"codex", []string{model}}}, t: &attemptT{TB: t}, name: "coding", model: model}
			o := c.assess()
			if got, why := verdict(o, 0, nil); got != tc.want || len(o.fidelity) != 0 {
				t.Errorf("step %d, %s, want %d", got, why, tc.want)
			}
		})
	}
}

func TestCrossProtocolCoverage(t *testing.T) {
	m := &matrix{out: t.TempDir(), unavailable: map[string]string{"claude-sonnet-5-5": "anthropic/claude-sonnet-5-5 HTTP 503"}}
	if m.finish("") == nil {
		t.Fatal("empty matrix passed")
	}
	for _, rw := range []row{matrixRows[0], switchRows[0]} {
		t.Run(rw.name(), func(t *testing.T) {
			r := &rowRun{m: m, row: rw}
			if len(rw.models) == 1 {
				r.runCase(t, matrixCase{name: "coding"})
			} else {
				r.runCase(t, matrixCase{name: "switch"})
			}
		})
	}
	if err := m.finish(""); err == nil || !strings.Contains(err.Error(), "2 unverified") {
		t.Errorf("only unverified cases: %v", err)
	}
	m.record(t, caseResult{Row: "codex@gpt-5.5", Case: "coding", Result: "pass"}, true)
	path := filepath.Join(m.out, "summary")
	if err := m.finish(path); err == nil || !strings.Contains(err.Error(), "2 unverified") {
		t.Errorf("a live pass alongside missing coverage: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"UNVERIFIED", "anthropic/claude-sonnet-5-5 HTTP 503", "effort low unverified", switchRows[0].name(), "switch", "codex@gpt-5.5"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in %s", want, b)
		}
	}
	b, err = os.ReadFile(filepath.Join(m.out, "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	var results []caseResult
	if err := json.Unmarshal(b, &results); err != nil || len(results) != 3 || results[0].Result != "unverified" || results[1].Result != "unverified" || results[2].Result != "pass" {
		t.Fatalf("matrix evidence: %s, %v", b, err)
	}
	m.record(t, caseResult{Row: "codex@claude-opus-5-5", Case: "reasoning", Result: "fail"}, false)
	if err := m.finish(""); err == nil || !strings.Contains(err.Error(), "1 failed, 2 unverified") {
		t.Fatalf("product failure alongside missing coverage: %v", err)
	}
}

func TestCrossProtocolVerifiedCoverage(t *testing.T) {
	m := &matrix{out: t.TempDir()}
	m.record(t, caseResult{Row: "pi@gemini-4-hydrogen", Case: "retry-429", Result: "pass"}, false)
	if m.finish("") == nil {
		t.Fatal("only injected coverage passed")
	}
	m.record(t, caseResult{Row: "codex@gpt-5.5", Case: "coding", Result: "pass"}, true)
	if err := m.finish(""); err != nil {
		t.Fatal(err)
	}
	if m.finish(m.out) == nil {
		t.Fatal("summary write error ignored")
	}
	m.record(t, caseResult{Row: "codex@claude-opus-5-5", Case: "reasoning", Result: "fail"}, false)
	if m.finish("") == nil {
		t.Fatal("mixed failure passed")
	}
}
