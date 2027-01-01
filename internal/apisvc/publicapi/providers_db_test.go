// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"bytes"
	"errors"
	"io/fs"
	"mime/multipart"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/agentdir"
	apimigrations "github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func apiDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := pgtest.Pool(t)
	if err := migrate.Apply(t.Context(), pool, apimigrations.Service, apimigrations.FS()); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestProvidersGetProtocols(t *testing.T) {
	ctx, pool := t.Context(), pgtest.Pool(t)
	before := fstest.MapFS{}
	files, err := fs.Glob(apimigrations.FS(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if name < "0011" {
			body, err := fs.ReadFile(apimigrations.FS(), name)
			if err != nil {
				t.Fatal(err)
			}
			before[name] = &fstest.MapFile{Data: body}
		}
	}
	if err := migrate.Apply(ctx, pool, apimigrations.Service, before); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ('prj_1', 'p', now());
INSERT INTO api_things (kind, project_id, id, doc) VALUES
  ('model provider', 'prj_1', 'a', '{"name":"a","kind":"anthropic"}'),
  ('model provider', 'prj_1', 'g', '{"name":"g","kind":"gemini"}'),
  ('model provider', 'prj_1', 'o', '{"name":"o","kind":"openai"}'),
  ('sandbox provider', 'prj_1', 's', '{"name":"s","kind":"gemini"}')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Apply(ctx, pool, apimigrations.Service, apimigrations.FS()); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT string_agg(id || ' ' || coalesce(doc->>'protocols', doc->>'kind'), ', ' ORDER BY id) FROM api_things`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `a ["anthropic"], o ["openai"], s gemini`; got != want {
		t.Errorf("after the migration: %s, want %s", got, want)
	}
}

func TestCheckModelsUnused(t *testing.T) {
	ctx, pool := t.Context(), apiDB(t)
	if _, err := pool.Exec(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ('prj_1', 'p', now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO api_template_versions (project_id, name, version, harness, model, small_model, digest, secrets, created_at, bundle) VALUES
  ('prj_1', 'main', 1, 'claude-code', 'big', NULL, $1, '[]', now(), ''), ('prj_1', 'small', 1, 'claude-code', 'big', 'tiny', $1, '[]', now(), '')`,
		"sha256:0000000000000000000000000000000000000000000000000000000000000000"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		gone     []string
		kept     []string
		lost     []string
		inUse    string
		template string
	}{
		{[]string{"big"}, nil, nil, "model big is in use by template ", "main@1"},
		{[]string{"tiny"}, nil, nil, "model tiny is in use by template small@1", "small@1"},
		{[]string{"other"}, nil, nil, "", ""},
		{nil, []string{"other", "tiny"}, []string{"claude-code", "pi"}, "model tiny is in use by template small@1", "small@1"},
		{nil, []string{"big", "tiny"}, []string{"codex"}, "", ""},
		{nil, []string{"big"}, nil, "", ""},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = (&Service{}).checkModelsUnused(ctx, tx, "prj_1", tc.gone, tc.kept, tc.lost)
		tx.Rollback(ctx)
		if tc.inUse == "" {
			if err != nil {
				t.Errorf("%+v: %v, want nil", tc, err)
			}
			continue
		}
		var apiErr *apierror.Error
		if !errors.As(err, &apiErr) || apiErr.Reason != "model_in_use" || !strings.HasPrefix(apiErr.Message, tc.inUse) ||
			apiErr.Details.GetTemplate() != tc.template {
			t.Errorf("%+v: %v, want model_in_use %q", tc, err, tc.inUse)
		}
	}
}

func TestTruncateKeepsWholeCharacters(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{{"ab密", 3, "ab"}, {"ab密", 5, "ab密"}, {"密码", 4, "密"}, {"a\xff", 4, "a\ufffd"}} {
		if got := truncate(c.in, c.n); got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func (e *forkEnv) untilWaiting(n int) {
	e.t.Helper()
	for deadline := time.Now().Add(time.Minute); e.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) != n; {
		if time.Now().After(deadline) {
			e.t.Fatalf("there are not %d requests that wait for a lock", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPublishingHoldsTheModelProviders(t *testing.T) {
	e := newForkEnv(t)
	now := corejson.FormatTime(time.Now())
	acme := &publicv1.ModelProvider{Name: "acme", Protocols: []string{"openai"}, KeyPreview: "k", Models: []*publicv1.ProviderModel{{Id: "m1"}}, Status: "ok",
		StatusChangedAt: now, CreatedAt: now, UpdatedAt: now}
	if err := modelproviders.Providers.Add(e.ctx, e.db, e.project, acme.Name, acme, []byte{0}); err != nil {
		t.Fatal(err)
	}
	bundle, err := agentdir.Pack(agentdir.Map(map[string][]byte{agentdir.FileName: []byte("name: reviewer\nharness: codex\nconfig:\n  model: acme/m1\n")}))
	if err != nil {
		t.Fatal(err)
	}
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	part, err := w.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(bundle)
	w.Close()
	answered := make(chan forkResult)
	send := func(method, path, contentType string, body []byte) {
		r, err := e.send(e.ctx, method, "/v1/projects/"+e.project+path, contentType, body, "", "")
		if err != nil {
			t.Error(err)
		}
		answered <- r
	}

	e.exec(`INSERT INTO api_template_numbers (project_id, name, last_version) VALUES ($1, 'reviewer', 0)`, e.project)
	late, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback(e.ctx)
	if _, err := late.Exec(e.ctx, `SELECT 1 FROM api_projects WHERE id = $1 FOR UPDATE`, e.project); err != nil {
		t.Fatal(err)
	}
	go send("POST", "/templates/reviewer/versions", w.FormDataContentType(), form.Bytes())
	e.untilWaiting(1)
	go send("DELETE", "/model-providers/acme", "", nil)
	e.untilWaiting(2)
	if err := late.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.want(<-answered, 200, "")
	e.want(<-answered, 409, "model_in_use")
}
