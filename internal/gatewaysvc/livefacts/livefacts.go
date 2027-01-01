// SPDX-License-Identifier: AGPL-3.0-only

package livefacts

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const (
	MigrationService = "gateway.livefacts"
	// A daemon is away when it was disconnected for longer, or said nothing for three beats: its gateway may have died with
	// the link.
	disconnectedFor = 5 * time.Second
	silentFor       = 45 * time.Second
)

//go:embed migrations
var migrationsFS embed.FS

func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

func Topic(sessionID string) string { return "live/" + sessionID }

type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type Rows interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Report keeps what a daemon says of a session beside its events. What it leaves out stays as it was.
func Report(ctx context.Context, pool *pgxpool.Pool, agentID string, epoch int64, r *linkv1.LiveReport) (changed bool, err error) {
	var at *time.Time
	if r.Facts != nil {
		checked, err := corejson.ParseTime(r.CheckedAt)
		if err != nil {
			return false, err
		}
		at = &checked
	}
	err = changes.BeginFunc(ctx, pool, func(tx *changes.Tx) error {
		err := tx.QueryRow(ctx, `WITH prev AS (SELECT row(facts, work, as_of) AS said FROM gw_session_live WHERE session_id = $2),
ok AS (SELECT 1 FROM gw_agents a JOIN gw_sessions s ON s.agent_id = a.agent_id
  WHERE a.agent_id = $1 AND a.epoch = $3 AND a.deleted_at IS NULL AND s.session_id = $2 AND NOT s.deleted FOR SHARE OF a)
INSERT INTO gw_session_live AS l (session_id, agent_id, epoch, facts, checked_at, work, as_of) SELECT $2, $1, $3, $4, $5, $6, $7 FROM ok
ON CONFLICT (session_id) DO UPDATE SET epoch = excluded.epoch, facts = coalesce(excluded.facts, l.facts),
  checked_at = coalesce(excluded.checked_at, l.checked_at), as_of = coalesce(excluded.as_of, l.as_of),
  work = CASE WHEN excluded.as_of IS NULL THEN l.work ELSE excluded.work END
  WHERE l.epoch < excluded.epoch OR (l.checked_at > excluded.checked_at) IS NOT TRUE
RETURNING (SELECT said FROM prev) IS DISTINCT FROM row(l.facts, l.work, l.as_of)`,
			agentID, r.SessionId, epoch, column(r.Facts), at, column(r.Work), r.AsOf).Scan(&changed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if changed {
			tx.Tell(Topic(r.SessionId))
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("livefacts: store: %w", err)
	}
	return changed, nil
}

func column(m proto.Message) any {
	if !m.ProtoReflect().IsValid() {
		return nil
	}
	return corejson.Column{Message: m}
}

// Queue reads what no event says of sessions, and for a list of them only whether their daemons are away. Work that is of
// an event which the log does not have yet is left out.
func Queue(b *pgx.Batch, ids []string, list bool, now time.Time) map[string]view.Beside {
	out := map[string]view.Beside{}
	b.Queue(`SELECT s.session_id, k.disconnected_since, k.last_heard, l.facts, l.checked_at, l.work, (SELECT seq FROM gw_events WHERE id = l.as_of)
FROM gw_sessions s LEFT JOIN gw_links k USING (agent_id) LEFT JOIN gw_session_live l ON l.session_id = s.session_id AND NOT $2
WHERE s.session_id = ANY($1)`, ids, list).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id string
			var disconnected, heard, checked *time.Time
			var asOf *int64
			facts, work := &corev1.LiveFacts{}, &corev1.LiveWork{}
			if err := rows.Scan(&id, &disconnected, &heard, corejson.Column{Message: facts}, &checked, corejson.Column{Message: work}, &asOf); err != nil {
				return fmt.Errorf("livefacts: read: %w", err)
			}
			one := view.Beside{Away: Away(disconnected, heard, now)}
			if checked != nil {
				one.Live = &publicv1.SessionLive{Facts: facts, CheckedAt: corejson.FormatTime(*checked)}
			}
			if asOf != nil {
				one.Work, one.AsOf = work, *asOf
			}
			out[id] = one
		}
		return rows.Err()
	})
	return out
}

// Away says whether nobody hears a daemon, by what its link has recorded.
func Away(disconnected, heard *time.Time, now time.Time) bool {
	return disconnected != nil && now.Sub(*disconnected) > disconnectedFor || heard != nil && now.Sub(*heard) > silentFor
}

func ReportHarness(ctx context.Context, q Execer, agentID string, epoch int64, harness string, facts *publicv1.AgentHarness, checkedAt time.Time) error {
	b, err := corejson.Marshal(&publicv1.AgentHarness{Commands: facts.GetCommands(), Subagents: facts.GetSubagents()})
	if err != nil {
		return fmt.Errorf("livefacts: encode harness: %w", err)
	}
	_, err = q.Exec(ctx, `INSERT INTO gw_agent_harness (agent_id, harness, facts, checked_at, epoch)
SELECT $1, $2, $3, $4, $5 FROM gw_agents WHERE agent_id = $1 AND epoch = $5 AND deleted_at IS NULL FOR SHARE
ON CONFLICT (agent_id, harness) DO UPDATE SET facts = excluded.facts, checked_at = excluded.checked_at, epoch = excluded.epoch
  WHERE gw_agent_harness.epoch < excluded.epoch OR gw_agent_harness.checked_at <= excluded.checked_at`,
		agentID, harness, b, checkedAt, epoch)
	if err != nil {
		return fmt.Errorf("livefacts: store harness: %w", err)
	}
	return nil
}

func Harnesses(ctx context.Context, q Rows, agentID string, harnesses []string) (*publicv1.AgentHarnesses, error) {
	rows, err := q.Query(ctx, `SELECT harness, facts, checked_at FROM gw_agent_harness WHERE agent_id = $1`, agentID)
	if err != nil {
		return nil, fmt.Errorf("livefacts: read harnesses: %w", err)
	}
	defer rows.Close()
	got := map[string]*publicv1.AgentHarness{}
	for rows.Next() {
		var h string
		var at time.Time
		f := &publicv1.AgentHarness{}
		if err := rows.Scan(&h, corejson.Column{Message: f}, &at); err != nil {
			return nil, fmt.Errorf("livefacts: read harnesses: %w", err)
		}
		checked := corejson.FormatTime(at)
		f.Harness, f.CheckedAt = h, &checked
		got[h] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("livefacts: read harnesses: %w", err)
	}
	out := &publicv1.AgentHarnesses{Harnesses: []*publicv1.AgentHarness{}}
	for _, h := range harnesses {
		f := got[h]
		if f == nil {
			f = &publicv1.AgentHarness{Harness: h}
		}
		out.Harnesses = append(out.Harnesses, f)
	}
	return out, nil
}

func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM gw_session_live WHERE agent_id = $1`, agentID); err != nil {
		return fmt.Errorf("livefacts: purge: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM gw_agent_harness WHERE agent_id = $1`, agentID); err != nil {
		return fmt.Errorf("livefacts: purge harnesses: %w", err)
	}
	return nil
}
