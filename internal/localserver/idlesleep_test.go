// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func TestDefaultInstanceTakesItsIdleSleep(t *testing.T) {
	home := Home{Dir: t.TempDir()}
	databaseURL := pgtest.URL(t)
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	fake := e2bfake.New()
	t.Cleanup(fake.Close)
	fake.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: "supervisor started\nwake=0\n"}, true
		}
		return sandbox.RunResult{}, false
	}
	ls := porttest.Listeners{}
	tf := newTestFile(t, ls.Bind(t, DefaultHost), ls.Bind(t, DefaultHost), databaseURL)
	tf.section("sandbox")["providers"].([]any)[0].(map[string]any)["idle_sleep_seconds"] = 300
	srv := runServer(t, tf, Options{Home: home.Dir, Listen: ls.Listen, Getenv: env(map[string]string{"PATH": os.Getenv("PATH")}),
		Sandbox: fake.Provider()}, 30*time.Second, 20*time.Second)
	project := srv.project
	c, err := paddock.NewClient(paddock.Options{BaseURL: srv.base, Credential: srv.key})
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	page, err := c.Project(project).SandboxProviders.ListPage(bg)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 1 || page.Data[0].ID != "local" || page.Data[0].Kind != "local" || !page.Data[0].Default || page.Data[0].Scope != "deployment" {
		t.Fatalf("the deployment instances the runtime gives: %+v", page.Data)
	}
	if _, err := c.Project(project).Templates.CreateVersion(bg, "idle", paddock.CreateVersionRequest{Bundle: flowBundle("idle")}); err != nil {
		t.Fatal(err)
	}
	ref := "idle@1"
	ag, err := c.Project(project).Agents.Create(bg, paddock.CreateAgentRequest{Template: &ref})
	if err != nil {
		t.Fatal(err)
	}
	if ag.Sandbox.IdleSleepSeconds != 300 {
		t.Fatalf("a new agent on the default instance reads an idle sleep of %d s, want 300 s", ag.Sandbox.IdleSleepSeconds)
	}
	if _, err := c.Agent(ag.ID).Sessions.Create(bg, paddock.CreateSessionRequest{Message: &paddock.SessionMessage{Text: "hello"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		var gateway, runtime sql.NullInt64
		err := db.QueryRowContext(bg, `SELECT (SELECT idle_sleep FROM gw_agent_lifecycle WHERE agent_id = $1),
  (SELECT (record -> 'idleSleep')::bigint / 1000000000 FROM runtime_sandboxes WHERE agent_id = $1)`, ag.ID).Scan(&gateway, &runtime)
		if err != nil {
			t.Fatal(err)
		}
		if gateway.Valid && runtime.Valid {
			if gateway.Int64 != 300 || runtime.Int64 != 300 {
				t.Fatalf("idle sleep: gateway %d s, runtime %d s, want 300 s", gateway.Int64, runtime.Int64)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent's idle sleep was never given: gateway %v, runtime %v", gateway, runtime)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
