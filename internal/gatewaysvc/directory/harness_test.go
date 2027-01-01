// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var errBehind = errors.New("behind")

var noon = time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)

type gateway struct {
	t     *testing.T
	db    *storetest.DB
	cache *directory.Cache
	dir   string
}

func newGateway(t *testing.T) *gateway {
	t.Helper()
	g := &gateway{t: t, db: storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		storetest.Migrations{Service: directory.MigrationService, FS: directory.Migrations()})}
	g.cache, g.dir = g.instance()
	return g
}

func (g *gateway) instance() (*directory.Cache, string) {
	g.t.Helper()
	dir := g.t.TempDir()
	cache, err := directory.New(g.t.Context(), directory.Options{Pool: g.db.Pool, Dir: dir})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { cache.Close() })
	return cache, dir
}

type making func(ctx context.Context, r *directory.Repo) (*directory.Commit, error)

func (g *gateway) commit(cache *directory.Cache, agentID, author string, make making) (*directory.Version, error) {
	ctx := g.t.Context()
	var v *directory.Version
	err := cache.Do(ctx, agentID, func(r *directory.Repo) error {
		c, err := make(ctx, r)
		if err != nil {
			return err
		}
		if follows, err := r.Descends(ctx, c.ID, r.State.LiveCommit); err != nil || !follows {
			return cmp.Or(err, errBehind)
		}
		is, err := r.Tree(ctx, c.ID)
		if err != nil {
			return err
		}
		was, err := r.Tree(ctx, r.State.LiveCommit)
		if err != nil {
			return err
		}
		v = &directory.Version{
			CommitID: c.ID, Previous: r.State.LiveCommit, Message: c.Message, Author: author, Files: []string{}, AcceptedAt: noon, Proved: author == directory.ByPaddock,
			Definition: &linkv1.Definition{Instructions: "AGENTS.md"}, Digests: map[string]string{},
			Answer: &linkv1.PushCommitResponse{Live: true, Lines: []string{"AGENTS.md: every conversation reads it from its next turn"}},
		}
		for _, change := range is.Changes(was) {
			v.Files = append(v.Files, change.Path)
		}
		before, err := directory.Find(ctx, g.db.Pool, agentID, r.State.LiveCommit)
		if errors.Is(err, directory.ErrNotFound) {
			before, err = &directory.Version{}, nil
		}
		if err == nil {
			v.TemplateVersion, err = r.TemplateVersion(ctx, c.ID, before)
		}
		if err != nil {
			return err
		}
		merged, err := r.Merge(ctx)
		if err != nil {
			return err
		}
		pack, err := r.Pack(ctx, c.ID)
		if err != nil {
			return err
		}
		return pgx.BeginFunc(ctx, g.db.Pool, func(tx pgx.Tx) error {
			if r.State.LiveCommit == "" {
				if err := directory.Create(ctx, tx, agentID, "", true); err != nil {
					return err
				}
			}
			return directory.Accept(ctx, tx, agentID, directory.Next{Version: v, Good: r.State.GoodCommit, Left: directory.StatusReplaced, Packs: []*directory.Pack{merged, pack}})
		})
	})
	return v, err
}

func edit(author, message string, files map[string]string) making {
	return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		content := map[string][]byte{}
		for path, text := range files {
			content[path] = []byte(text)
			if text == deleted {
				content[path] = nil
			}
		}
		tree, err := r.Edit(ctx, r.State.LiveCommit, content)
		if err != nil {
			return nil, err
		}
		return r.Create(ctx, directory.Draft{Tree: tree, Parent: r.State.LiveCommit, Message: message, Author: author, At: noon})
	}
}

const deleted = "\x00deleted"

func (g *gateway) must(v *directory.Version, err error) *directory.Version {
	g.t.Helper()
	if err != nil {
		g.t.Fatal(err)
	}
	return v
}

func (g *gateway) create(agentID string, files map[string]string) *directory.Version {
	g.t.Helper()
	return g.must(g.commit(g.cache, agentID, directory.ByPaddock, edit(directory.ByPaddock, "A new agent", files)))
}

func (g *gateway) develop(agentID, message string, files map[string]string) *directory.Version {
	g.t.Helper()
	return g.must(g.commit(g.cache, agentID, directory.ByDeveloper, edit(directory.ByDeveloper, message, files)))
}

func (g *gateway) push(agentID, commit string, pack []byte) (*directory.Version, error) {
	return g.commit(g.cache, agentID, directory.ByAgent, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		return g.taking(commit, bytes.NewReader(pack))(ctx, r)
	})
}

func (g *gateway) taking(commit string, pack io.Reader) making {
	return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		upload, err := g.cache.Receive(pack)
		if err != nil {
			return nil, err
		}
		defer upload.Close()
		return r.Take(ctx, commit, upload)
	}
}

func (g *gateway) read(cache *directory.Cache, agentID, commit string) map[string]string {
	g.t.Helper()
	files := map[string]string{}
	err := cache.Do(g.t.Context(), agentID, func(r *directory.Repo) error {
		t, err := r.Tree(g.t.Context(), cmp.Or(commit, r.State.LiveCommit))
		if err != nil {
			return err
		}
		for _, f := range t.Files() {
			b, err := t.Read(f.Path)
			if err != nil {
				return err
			}
			files[f.Path] = string(b)
		}
		return nil
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return files
}

func (g *gateway) live(agentID string) *directory.Version {
	g.t.Helper()
	v, err := directory.Live(g.t.Context(), g.db.Pool, agentID)
	if err != nil {
		g.t.Fatal(err)
	}
	return v
}

type sandbox struct {
	*directorytest.Clone
	t       *testing.T
	g       *gateway
	agentID string
}

func (g *gateway) sandbox(agentID string) *sandbox {
	g.t.Helper()
	return &sandbox{Clone: directorytest.NewClone(g.t, g.db.Pool, agentID), t: g.t, g: g, agentID: agentID}
}

func (s *sandbox) push() (*directory.Version, error) {
	s.t.Helper()
	head := s.Git("rev-parse", "HEAD")
	return s.g.push(s.agentID, head, s.Pack(head, "origin/main"))
}

func refusal(t *testing.T, err error) string {
	t.Helper()
	var r *directory.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	return strings.Join(r.Problems, "\n")
}
