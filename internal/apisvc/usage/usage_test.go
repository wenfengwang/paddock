// SPDX-License-Identifier: AGPL-3.0-only

package usage_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var t0 = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func newStore(t *testing.T, now *time.Time) (*usage.Store, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.Pool(t)
	if err := migrate.Apply(ctx, pool, migrations.Service, migrations.FS()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"prj_1", "prj_2"} {
		if _, err := pool.Exec(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'p', now())`, p); err != nil {
			t.Fatal(err)
		}
	}
	return &usage.Store{DB: pool, Now: func() time.Time { return *now }}, pool
}

func count(t *testing.T, db *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// read shows rows as their fields, then the tokens, the requests with their errors and time, and the sandbox time.
func read(t *testing.T, db *pgxpool.Pool, q usage.Query) []string {
	t.Helper()
	list, err := usage.Read(t.Context(), db, q)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range list {
		var fields []string
		for _, f := range []*string{r.Start, r.Agent, r.Session, r.Scope, r.Provider, r.Model, r.Mode} {
			if f != nil {
				fields = append(fields, strings.TrimSuffix(strings.TrimPrefix(*f, "2026-12-"), ":00.000Z"))
			}
		}
		u := r.GetUsage()
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s: %d %d %d %d, %d %d %d, %g %g %g", strings.Join(fields, " "), u.InputTokens, u.OutputTokens, u.CacheReadTokens,
			u.CacheWriteTokens, r.Requests, r.Errors, r.DurationMs, r.Seconds, r.VcpuSeconds, r.GibSeconds)))
	}
	return out
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %s\nwant %s", what, strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

func call(id string, at time.Time) usage.ModelCall {
	return usage.ModelCall{ID: id, At: at, Project: "prj_1", Agent: "agt_1", Session: "ses_1", Provider: "builtin", Scope: usage.ScopeDeployment, Model: "m",
		ReportKind: usage.ReportFinal, Usage: usage.Tokens{Input: 10, Output: 5, CacheRead: 100, CacheWrite: 7}, DurationMs: 300, OK: true}
}

func run(start, end time.Time) usage.SandboxRun {
	return usage.SandboxRun{Project: "prj_1", Agent: "agt_1", Provider: "e2b", Scope: usage.ScopeDeployment, StartedAt: start, EndedAt: end, VCPUs: 2, MemoryGiB: 4}
}

func TestWhatRecordsAddUpTo(t *testing.T) {
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	with := func(c usage.ModelCall, change func(*usage.ModelCall)) usage.ModelCall { change(&c); return c }
	const minute, second, ms = time.Minute, time.Second, time.Millisecond
	for name, tc := range map[string]struct {
		calls []usage.ModelCall
		runs  []usage.SandboxRun
		want  []string
	}{
		"calls of two hours": {
			calls: []usage.ModelCall{call("1", at(5*minute+10*second)), call("2", at(5*minute+50*second)), with(call("3", at(50*minute)), func(c *usage.ModelCall) { c.OK = false }), call("4", at(70*minute))},
			want:  []string{"04T10:00 agt_1 ses_1 deployment builtin m: 30 15 300 21, 3 1 900, 0 0 0", "04T11:00 agt_1 ses_1 deployment builtin m: 10 5 100 7, 1 0 300, 0 0 0"},
		},
		"the first and the last moment of an hour": {
			calls: []usage.ModelCall{call("1", at(0)), call("2", at(60*minute-ms)), call("3", at(60*minute))},
			want:  []string{"04T10:00 agt_1 ses_1 deployment builtin m: 20 10 200 14, 2 0 600, 0 0 0", "04T11:00 agt_1 ses_1 deployment builtin m: 10 5 100 7, 1 0 300, 0 0 0"},
		},
		"a call without a session, one in another mode": {
			calls: []usage.ModelCall{with(call("1", at(0)), func(c *usage.ModelCall) { c.Session = "" }), with(call("2", at(0)), func(c *usage.ModelCall) { c.Mode = "fast" })},
			want:  []string{"04T10:00 agt_1 deployment builtin m: 10 5 100 7, 1 0 300, 0 0 0", "04T10:00 agt_1 ses_1 deployment builtin m fast: 10 5 100 7, 1 0 300, 0 0 0"},
		},
		"a call without a report": {
			calls: []usage.ModelCall{with(call("1", at(0)), func(c *usage.ModelCall) { c.ReportKind, c.Usage, c.OK = usage.ReportMissing, usage.Tokens{}, false })},
			want:  []string{"04T10:00 agt_1 ses_1 deployment builtin m: 0 0 0 0, 1 1 300, 0 0 0"},
		},
		"a run within an hour": {
			runs: []usage.SandboxRun{run(at(20*minute+30*second), at(23*minute+15*second))},
			want: []string{"04T10:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 165 330 660"},
		},
		"a run across hours": {
			runs: []usage.SandboxRun{run(at(20*minute), at(170*minute))},
			want: []string{"04T10:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 2400 4800 9600", "04T11:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 3600 7200 14400", "04T12:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 3000 6000 12000"},
		},
		"runs that follow each other over a full hour": {
			runs: []usage.SandboxRun{run(at(55*minute), at(60*minute-500*ms)), run(at(60*minute-500*ms), at(60*minute+250*ms)), run(at(60*minute+250*ms), at(65*minute))},
			want: []string{"04T10:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 300 600 1200", "04T11:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 300 600 1200"},
		},
		"a run from one full hour to the next": {
			runs: []usage.SandboxRun{run(at(0), at(60*minute))},
			want: []string{"04T10:00 agt_1 deployment e2b: 0 0 0 0, 0 0 0, 3600 7200 14400"},
		},
		"a run of a sandbox without a size": {
			runs: []usage.SandboxRun{{Project: "prj_1", Agent: "agt_1", Provider: "sbp_1", Scope: usage.ScopeProject, StartedAt: at(0), EndedAt: at(10 * minute)}},
			want: []string{"04T10:00 agt_1 project sbp_1: 0 0 0 0, 0 0 0, 600 0 0"},
		},
		"a run that ended at once": {runs: []usage.SandboxRun{run(at(0), at(0))}},
	} {
		t.Run(name, func(t *testing.T) {
			now := at(3 * time.Hour)
			s, db := newStore(t, &now)
			for range 2 {
				for _, c := range tc.calls {
					if err := s.RecordModelCall(t.Context(), c); err != nil {
						t.Fatal(err)
					}
				}
				for _, r := range tc.runs {
					if err := s.RecordSandboxRun(t.Context(), r); err != nil {
						t.Fatal(err)
					}
				}
			}
			same(t, "the sums", read(t, db, usage.Query{Project: "prj_1", Bucket: "hour", Group: []string{"agent", "session", "provider", "model", "mode"}}), tc.want...)
			if n := count(t, db, `SELECT count(*) FROM api_usage_records`); n != len(tc.calls)+len(tc.runs) {
				t.Errorf("%d raw records", n)
			}
		})
	}
}

func TestDeploymentHours(t *testing.T) {
	now := t0.Add(3 * time.Hour)
	s, _ := newStore(t, &now)
	ctx := t.Context()
	next := t0.Add(time.Hour)
	for i, tc := range []struct {
		project, agent, scope, mode string
		at                          time.Time
	}{
		{"prj_1", "agt_1", usage.ScopeDeployment, "", t0},
		{"prj_1", "agt_2", usage.ScopeDeployment, "", t0.Add(time.Minute)},
		{"prj_1", "agt_1", usage.ScopeDeployment, "fast", t0},
		{"prj_1", "agt_1", usage.ScopeProject, "", t0},
		{"prj_2", "agt_3", usage.ScopeDeployment, "", t0},
		{"prj_2", "agt_3", usage.ScopeDeployment, "", next.Add(-time.Second)},
		{"prj_1", "agt_1", usage.ScopeDeployment, "", t0.Add(-time.Second)},
		{"prj_1", "agt_1", usage.ScopeDeployment, "", next},
	} {
		call := usage.ModelCall{ReportKind: usage.ReportFinal, ID: fmt.Sprintf("mcall_%d", i), At: tc.at, Project: tc.project, Agent: tc.agent,
			Provider: "shared", Scope: tc.scope, Model: "m", Mode: tc.mode,
			Usage: usage.Tokens{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4}, OK: true}
		for range 2 {
			if err := s.RecordModelCall(ctx, call); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, scope := range []string{usage.ScopeDeployment, usage.ScopeDeployment, usage.ScopeProject} {
		run := usage.SandboxRun{Project: "prj_1", Agent: fmt.Sprintf("agt_%d", i), Scope: scope, Provider: "sandbox",
			StartedAt: next.Add(-time.Second), EndedAt: next.Add(time.Second), VCPUs: 0.5, MemoryGiB: 2}
		if err := s.RecordSandboxRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	check := func(projects []string, from, to time.Time, want ...usage.DeploymentHour) {
		t.Helper()
		got, err := s.DeploymentHours(ctx, projects, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("deployment hours for %v in [%s, %s): %+v, want %+v", projects, from, to, got, want)
		}
		for _, row := range want {
			if !slices.Contains(got, row) {
				t.Errorf("missing %+v in %+v", row, got)
			}
		}
	}
	two := usage.DeploymentHour{ReportKind: "final", Outcome: "success", Project: "prj_2", Hour: t0, Model: "m", InputTokens: 2, OutputTokens: 4, CacheReadTokens: 6, CacheWriteTokens: 8}
	check(nil, t0, next)
	check([]string{"prj_2"}, t0, next, two)
	check([]string{"prj_1", "prj_2", "prj_1"}, t0, next, two,
		usage.DeploymentHour{ReportKind: "final", Outcome: "success", Project: "prj_1", Hour: t0, Model: "m", InputTokens: 2, OutputTokens: 4, CacheReadTokens: 6, CacheWriteTokens: 8},
		usage.DeploymentHour{ReportKind: "final", Outcome: "success", Project: "prj_1", Hour: t0, Model: "m", RequestedMode: "fast", InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4},
		usage.DeploymentHour{Project: "prj_1", Hour: t0, VCPUSeconds: 1, GiBSeconds: 4})
	check([]string{"prj_1"}, t0.Add(30*time.Minute), next.Add(30*time.Minute),
		usage.DeploymentHour{ReportKind: "final", Outcome: "success", Project: "prj_1", Hour: next, Model: "m", InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4},
		usage.DeploymentHour{Project: "prj_1", Hour: next, VCPUSeconds: 1, GiBSeconds: 4})
}

func TestReportsSurviveTheSumsAndRetention(t *testing.T) {
	now := t0.Add(time.Hour)
	s, db := newStore(t, &now)
	ctx := t.Context()
	for i, r := range []struct {
		model, scope, mode, speed, kind string
		ok                              bool
		n                               int64
	}{
		{"m", "deployment", "fast", "fast", "final", true, 1},
		{"m", "deployment", "fast", "fast", "final", true, 1},
		{"m", "deployment", "fast", "standard", "final", true, 2},
		{"m", "deployment", "fast", "", "final", true, 4},
		{"m", "deployment", "fast", "", "final", false, 8},
		{"m", "deployment", "fast", "", "partial", false, 16},
		{"m", "deployment", "fast", "", "missing", false, 0},
		{"m", "project", "fast", "fast", "final", true, 32},
		{"gemini", "deployment", "", "", "final", true, 64},
		{"gemini", "deployment", "", "", "partial", false, 128},
	} {
		call := usage.ModelCall{ID: fmt.Sprintf("mcall_%d", i), Project: "prj_1", Agent: "agt_1", Session: "ses_1", At: t0, Provider: "same", Scope: r.scope, Model: r.model,
			Mode: r.mode, ServedSpeed: r.speed, ReportKind: r.kind, OK: r.ok, Usage: usage.Tokens{Input: r.n, Output: 2 * r.n, CacheRead: 3 * r.n, CacheWrite: 4 * r.n}}
		if err := s.RecordModelCall(ctx, call); err != nil {
			t.Fatal(err)
		}
		if count(t, db, `SELECT count(*) FROM api_usage_records WHERE id=$1 AND COALESCE(doc->>'servedSpeed', '')=$2 AND doc->>'reportKind'=$3
  AND (doc->>'ok')::bool=$4 AND (doc#>>'{usage,inputTokens}')::bigint=$5`, call.ID, r.speed, r.kind, r.ok, r.n) != 1 {
			t.Fatalf("wrong raw record for %s", call.ID)
		}
	}
	now = t0.Add(usage.Retention + time.Minute)
	if err := s.Sweep(ctx); err != nil || count(t, db, `SELECT count(*) FROM api_usage_records`) != 0 {
		t.Fatalf("raw records are left after the sweep, %v", err)
	}
	hours, err := s.DeploymentHours(ctx, []string{"prj_1"}, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := map[[5]string]int64{
		{"m", "fast", "fast", "final", "success"}:     2,
		{"m", "fast", "standard", "final", "success"}: 2,
		{"m", "fast", "", "final", "success"}:         4,
		{"m", "fast", "", "final", "failure"}:         8,
		{"m", "fast", "", "partial", "failure"}:       16,
		{"m", "fast", "", "missing", "failure"}:       0,
		{"gemini", "", "", "final", "success"}:        64,
		{"gemini", "", "", "partial", "failure"}:      128,
	}
	for _, h := range hours {
		key := [5]string{h.Model, h.RequestedMode, h.ServedSpeed, h.ReportKind, h.Outcome}
		n, ok := want[key]
		if !ok || h.InputTokens != n || h.OutputTokens != 2*n || h.CacheReadTokens != 3*n || h.CacheWriteTokens != 4*n {
			t.Errorf("unexpected deployment hour: %+v", h)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("missing deployment groups: %v", want)
	}
	byModel := []string{"provider", "model", "mode"}
	for name, q := range map[string]usage.Query{"the project": {Project: "prj_1"}, "the agent": {Agents: []string{"agt_1"}}, "the session": {Agents: []string{"agt_1"}, Session: "ses_1"}} {
		same(t, "the total of "+name, read(t, db, q), ": 256 512 768 1024, 10 4 0, 0 0 0")
		q.Group = byModel
		same(t, name+" by model", read(t, db, q), "deployment same gemini: 192 384 576 768, 2 1 0, 0 0 0", "deployment same m fast: 32 64 96 128, 7 3 0, 0 0 0",
			"project same m fast: 32 64 96 128, 1 0 0, 0 0 0")
	}
}

func TestARecordIsThereWholeAndOnce(t *testing.T) {
	now := t0.Add(time.Hour)
	s, db := newStore(t, &now)
	other, err := pgxpool.New(t.Context(), db.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	two := []*usage.Store{s, {DB: other, Now: s.Now}}
	for name, tc := range map[string]struct {
		id     string
		record func(*usage.Store) error
		sums   string
	}{
		"a call": {"mcall_1", func(s *usage.Store) error { return s.RecordModelCall(t.Context(), call("mcall_1", t0)) },
			`SELECT count(*) FROM api_usage WHERE model = 'm' AND input_tokens = 10 AND requests = 1`},
		"a run": {"agt_1@2026-12-04T09:59:59.123Z", func(s *usage.Store) error {
			return s.RecordSandboxRun(t.Context(), run(t0.Add(-877*time.Millisecond+400*time.Microsecond), t0.Add(time.Minute)))
		}, `SELECT count(*) / 2 FROM api_usage WHERE model = '' AND seconds IN (0.8766, 60)`},
	} {
		left := func() (raw, sums int) {
			return count(t, db, `SELECT count(*) FROM api_usage_records WHERE id = $1`, tc.id), count(t, db, tc.sums)
		}
		for _, died := range []bool{false, true} {
			lock, err := db.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lock.Exec(t.Context(), `LOCK TABLE api_usage IN EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.record(two[1]) }()
			for end := time.Now().Add(time.Minute); count(t, db, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'INSERT INTO api_usage (%'`) == 0; {
				if time.Now().After(end) {
					t.Fatalf("%s: its sum does not wait", name)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if raw, sums := left(); raw+sums != 0 {
				t.Errorf("%s: %d raw and %d summed are seen before both are there", name, raw, sums)
			}
			if !died {
				if _, err := db.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'INSERT INTO api_usage (%'`); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err == nil {
					t.Errorf("%s: no error without its connection", name)
				}
			}
			if err := lock.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if raw, sums := left(); !died && raw+sums != 0 {
				t.Errorf("%s: %d raw and %d summed are left of a write that was cut", name, raw, sums)
			}
			if died {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				if err := tc.record(two[i%2]); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if raw, sums := left(); raw != 1 || sums != 1 {
			t.Errorf("%s: %d raw and %d summed after it came nine times, want one of each", name, raw, sums)
		}
	}
}

func TestEachReadIsPlannedForItself(t *testing.T) {
	now := t0
	_, db := newStore(t, &now)
	conn, err := db.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for range 10 {
		if _, err := usage.Read(t.Context(), conn, usage.Query{Project: "prj_1", Bucket: "day", Group: []string{"agent"}}); err != nil {
			t.Fatal(err)
		}
	}
	var shared int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM pg_prepared_statements WHERE generic_plans > 0 AND statement LIKE $1`, "%api_usage%").Scan(&shared); err != nil {
		t.Fatal(err)
	}
	if shared != 0 {
		t.Fatal("one plan serves every read: it goes through the whole table, also for one session")
	}
}

func TestReadsCoverTheMinutesOfThePeriod(t *testing.T) {
	now := t0.Add(5 * time.Hour)
	s, db := newStore(t, &now)
	const second, minute, hour = time.Second, time.Minute, time.Hour
	for i, at := range []time.Duration{-time.Millisecond, 0, 59 * second, minute, 150 * minute, 3 * hour} {
		c := call(fmt.Sprintf("mcall_%d", i), t0.Add(at))
		c.Usage = usage.Tokens{Input: []int64{1, 10, 100, 1000, 10000, 100000}[i]}
		if err := s.RecordModelCall(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordSandboxRun(t.Context(), run(t0.Add(-10*second), t0.Add(70*second))); err != nil {
		t.Fatal(err)
	}
	const all, none = time.Duration(-1 << 62), time.Duration(1 << 62)
	for _, tc := range []struct {
		from, to time.Duration
		input    int64
		seconds  float64
	}{
		{all, none, 111111, 80},
		{0, minute, 110, 60},
		{time.Microsecond, second, 110, 60},
		{59 * second, minute, 110, 60},
		{59 * second, minute + time.Microsecond, 1110, 70},
		{-second, 0, 1, 10},
		{-second, second, 111, 70},
		{2 * hour, none, 110000, 0},
		{all, 0, 1, 10},
		{4 * hour, none, 0, 0},
		{minute, minute, 0, 0},
	} {
		q := usage.Query{Agents: []string{"agt_1"}}
		if tc.from != all {
			q.From = new(t0.Add(tc.from))
		}
		if tc.to != none {
			q.To = new(t0.Add(tc.to))
		}
		sum := func(q usage.Query) (list []*publicv1.UsageRow, input int64, seconds float64) {
			list, err := usage.Read(t.Context(), db, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range list {
				input, seconds = input+r.GetUsage().GetInputTokens(), seconds+r.GetSeconds()
			}
			return list, input, seconds
		}
		for _, bucket := range []string{"", "hour", "day"} {
			q.Bucket = bucket
			list, input, seconds := sum(q)
			if input != tc.input || seconds != tc.seconds || bucket == "" && len(list) != 1 {
				t.Errorf("the agent in [%s, %s) by %q: %v, want %d tokens and %g s", tc.from, tc.to, bucket, list, tc.input, tc.seconds)
			}
		}
		q.Session = "ses_1"
		if list, input, seconds := sum(q); input != tc.input || seconds != 0 {
			t.Errorf("the session in [%s, %s): %v, want %d tokens and no sandbox", tc.from, tc.to, list, tc.input)
		}
	}
}

func TestThePartsOfAnHourAddUpToIt(t *testing.T) {
	now := t0.Add(8 * time.Hour)
	s, db := newStore(t, &now)
	at := func(clock string) time.Time {
		v, err := time.Parse(time.RFC3339, "2026-12-04T"+clock+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for i, clock := range []string{"13:59:59", "14:00:00", "14:36:59", "14:37:00", "14:59:59", "15:00:00"} {
		c := call(fmt.Sprintf("mcall_%d", i), at(clock))
		c.OK = clock != "14:36:59"
		if err := s.RecordModelCall(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range [][2]string{{"13:55:00", "14:05:00"}, {"14:30:30", "14:40:30"}, {"14:55:00", "15:05:00"}} {
		if err := s.RecordSandboxRun(t.Context(), run(at(r[0]), at(r[1]))); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ from, to, calls, sandbox string }{
		{"14:00:00", "14:37:00", "20 10 200 14, 2 1 600, 0 0 0", "0 0 0 0, 0 0 0, 690 1380 2760"},
		{"14:37:00", "15:00:00", "20 10 200 14, 2 0 600, 0 0 0", "0 0 0 0, 0 0 0, 510 1020 2040"},
		{"14:00:00", "15:00:00", "40 20 400 28, 4 1 1200, 0 0 0", "0 0 0 0, 0 0 0, 1200 2400 4800"},
	} {
		same(t, "from "+tc.from+" to "+tc.to,
			read(t, db, usage.Query{Project: "prj_1", From: new(at(tc.from)), To: new(at(tc.to)), Bucket: "hour", Group: []string{"provider", "model", "mode"}}),
			"04T14:00 deployment builtin m: "+tc.calls, "04T14:00 deployment e2b: "+tc.sandbox)
	}
}

func TestBucketsSumTheirMinutes(t *testing.T) {
	start := time.Date(2026, 12, 3, 21, 37, 0, 0, time.UTC)
	now := start.Add(30 * time.Hour)
	s, db := newStore(t, &now)
	type key struct{ start, agent, model string }
	day, hour := 24*time.Hour, time.Hour
	tokens, seconds := map[time.Duration]map[key]int64{hour: {}, day: {}}, map[time.Duration]map[key]float64{hour: {}, day: {}}
	for i := range 60 {
		c := call(fmt.Sprintf("mcall_%d", i), start.Add(time.Duration(i*23)*time.Minute+time.Duration(i%7)*time.Second))
		c.Agent, c.Model, c.Session, c.Usage = fmt.Sprintf("agt_%d", i%2), fmt.Sprintf("m%d", i%3), fmt.Sprintf("ses_%d", i%4), usage.Tokens{Output: int64(i + 1)}
		if err := s.RecordModelCall(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		for b := range tokens {
			tokens[b][key{corejson.FormatTime(c.At.Truncate(b)), c.Agent, c.Model}] += c.Usage.Output
		}
	}
	for i := range 12 {
		begin := start.Add(time.Duration(i*110)*time.Minute + 13*time.Second)
		r := run(begin, begin.Add(time.Duration(40+i*7)*time.Minute+time.Duration(i)*time.Second))
		r.Agent = fmt.Sprintf("agt_%d", i%2)
		if err := s.RecordSandboxRun(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		for at := begin; at.Before(r.EndedAt); at = at.Add(time.Second) {
			for b := range seconds {
				seconds[b][key{start: corejson.FormatTime(at.Truncate(b)), agent: r.Agent}]++
			}
		}
	}
	for bucket, b := range map[string]time.Duration{"hour": hour, "day": day} {
		list, err := usage.Read(t.Context(), db, usage.Query{Project: "prj_1", Bucket: bucket, Group: []string{"agent", "model"}})
		if err != nil {
			t.Fatal(err)
		}
		gotTokens, gotSeconds := map[key]int64{}, map[key]float64{}
		for _, r := range list {
			k := key{r.GetStart(), r.GetAgent(), r.GetModel()}
			if r.GetSeconds() > 0 {
				gotSeconds[k] = r.GetSeconds()
			} else {
				gotTokens[k] = r.GetUsage().GetOutputTokens()
			}
		}
		if !maps.Equal(gotTokens, tokens[b]) {
			t.Errorf("model usage by %s: %v, want %v", bucket, gotTokens, tokens[b])
		}
		if !maps.Equal(gotSeconds, seconds[b]) {
			t.Errorf("sandbox usage by %s: %v, want %v", bucket, gotSeconds, seconds[b])
		}
	}
	if n := count(t, db, `SELECT count(DISTINCT date_trunc('day', minute, 'UTC')) FROM api_usage WHERE model <> ''`); n != 2 {
		t.Fatalf("the calls span %d days, want 2", n)
	}
}

func TestSweepDeletesOnlyOldRawRecords(t *testing.T) {
	now := t0.Add(-70 * time.Hour)
	s, db := newStore(t, &now)
	for i, age := range []time.Duration{73 * time.Hour, 71 * time.Hour} {
		at := t0.Add(-age)
		if err := s.RecordModelCall(t.Context(), call(fmt.Sprintf("mcall_%d", i), at)); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordSandboxRun(t.Context(), run(at.Add(-time.Minute), at)); err != nil {
			t.Fatal(err)
		}
	}
	now = t0
	if err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c := count(t, db, `SELECT count(*) FROM api_usage_records WHERE at >= $1`, t0.Add(-usage.Retention)); c != 2 || c != count(t, db, `SELECT count(*) FROM api_usage_records`) {
		t.Fatalf("raw records left %d", c)
	}
	same(t, "the usage", read(t, db, usage.Query{Project: "prj_1"}), ": 20 10 200 14, 2 0 600, 120 240 480")
}

func TestRecordsOlderThanTheRetentionAreNotWritten(t *testing.T) {
	now := t0
	s, db := newStore(t, &now)
	if err := s.RecordModelCall(t.Context(), call("mcall_1", t0.Add(-80*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSandboxRun(t.Context(), run(t0.Add(-80*time.Hour), t0.Add(-73*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if c := count(t, db, `SELECT count(*) FROM api_usage`); c != 0 {
		t.Fatalf("%d sums", c)
	}
}

func TestNoUsageIsWrittenForADeletedProject(t *testing.T) {
	now := t0
	s, db := newStore(t, &now)
	if _, err := db.Exec(t.Context(), `DELETE FROM api_projects WHERE id = 'prj_1'`); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"prj_1", "prj_missing"} {
		c, r := call("mcall_"+p, t0), run(t0.Add(-time.Minute), t0)
		c.Project, r.Project = p, p
		if err := s.RecordModelCall(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordSandboxRun(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, db, `SELECT (SELECT count(*) FROM api_usage) + (SELECT count(*) FROM api_usage_records)`); n != 0 {
		t.Fatalf("%d rows", n)
	}
}

func TestADeploymentAndAProjectProviderSharingANameStayApart(t *testing.T) {
	now := t0.Add(time.Hour)
	s, db := newStore(t, &now)
	for i, scope := range []string{usage.ScopeDeployment, usage.ScopeProject, usage.ScopeProject} {
		c := call(fmt.Sprintf("mcall_%d", i), t0.Add(time.Duration(i)*time.Minute))
		c.Provider, c.Scope, c.Usage = "anthropic", scope, usage.Tokens{Input: int64(10 * (i + 1))}
		if err := s.RecordModelCall(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		r := run(t0.Add(time.Duration(10*i)*time.Minute), t0.Add(time.Duration(10*i+5)*time.Minute))
		r.Scope = scope
		if err := s.RecordSandboxRun(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	same(t, "by provider", read(t, db, usage.Query{Project: "prj_1", Group: []string{"provider"}}),
		"deployment anthropic: 10 0 0 0, 1 0 300, 0 0 0", "deployment e2b: 0 0 0 0, 0 0 0, 300 600 1200",
		"project anthropic: 50 0 0 0, 2 0 600, 0 0 0", "project e2b: 0 0 0 0, 0 0 0, 600 1200 2400")
	same(t, "the total", read(t, db, usage.Query{Project: "prj_1"}), ": 60 0 0 0, 3 0 900, 900 1800 3600")
}

func TestARecordNeedsItsScope(t *testing.T) {
	now := t0
	s, _ := newStore(t, &now)
	for _, scope := range []string{"", "builtin"} {
		c, r := call("mcall_1", t0), run(t0.Add(-time.Minute), t0)
		c.Scope, r.Scope = scope, scope
		if err := s.RecordModelCall(t.Context(), c); err == nil {
			t.Fatalf("a model call with scope %q was taken", scope)
		}
		if err := s.RecordSandboxRun(t.Context(), r); err == nil {
			t.Fatalf("a sandbox run with scope %q was taken", scope)
		}
	}
}

func TestARecordNeedsItsProviderAndModel(t *testing.T) {
	now := t0
	s, _ := newStore(t, &now)
	noProvider, noModel, ran := call("mcall_1", t0), call("mcall_1", t0), run(t0.Add(-time.Minute), t0)
	noProvider.Provider, noModel.Model, ran.Provider = "", "", ""
	for _, err := range []error{s.RecordModelCall(t.Context(), noProvider), s.RecordModelCall(t.Context(), noModel), s.RecordSandboxRun(t.Context(), ran)} {
		if err == nil {
			t.Fatal("a record without its provider or its model was taken")
		}
	}
}
