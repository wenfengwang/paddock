// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
)

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// seed appends events that nothing is projected from.
func (e *env) seed(evs ...*corev1.Event) {
	e.t.Helper()
	storetest.Append(e.t, e.db.Store(eventstore.Options{Now: e.clock.Now}).Log(e.agent), evs...)
}

func (e *env) seedMessages(session, thread, turn string, n, size int) {
	e.t.Helper()
	last, text := e.head(), strings.Repeat("x", size)
	evs := make([]*corev1.Event, n)
	for i := range evs {
		evs[i] = e.eventOn(session, thread, &turn, "message.created", fmt.Sprintf(`{"state":"complete","message":{"id":"msg_seed%d","kind":"assistant.text","text":%q,"replyTo":null,"metadata":{}}}`, last+int64(i), text))
	}
	e.seed(evs...)
	e.exec(`UPDATE gw_sessions SET last_seq = $2, last_activity_at = now() WHERE session_id = $1`, session, last+int64(n))
}

type historyRows struct {
	events, heads, objects int64
}

func (r historyRows) storedPage(per int) bool {
	// The events of whole turns, with the turns' start and end, and the next page's boundary.
	const page = 20
	return r.heads > 0 && r.objects > 0 && r.objects <= page+2 && r.events > 0 && r.events <= page*int64(per+2)+2
}

type historyTrace struct {
	mu     sync.Mutex
	synced int64
	rows   historyRows
}

type historyQueryKey struct{}

func (*historyTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, historyQueryKey{}, d)
}

func (q *historyTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	query := ctx.Value(historyQueryKey{}).(pgx.TraceQueryStartData)
	q.record(query.SQL, query.Args, d.CommandTag, false)
}

func (*historyTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (q *historyTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	q.record(d.SQL, d.Args, d.CommandTag, true)
}

func (*historyTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

var historyPayload = regexp.MustCompile(`\bevent\b|(?:\bselect|,)\s*(?:\w+\.)?\*`)

func (q *historyTrace) record(sql string, args []any, tag pgconn.CommandTag, batch bool) {
	n := tag.RowsAffected()
	if !tag.Select() || n == 0 {
		return
	}
	sql = strings.ToLower(sql)
	q.mu.Lock()
	defer q.mu.Unlock()
	if strings.Contains(sql, "gw_events") && !strings.Contains(sql, "gw_session_live") && (n > 1 || historyPayload.MatchString(sql)) {
		// The watch's empty tail poll returns one log head with NULL event columns.
		if emptyTail := n == 1 && len(args) > 1 && args[1] == q.synced && strings.Contains(sql, "seq > $2"); !emptyTail {
			q.rows.events += n
		}
	}
	if strings.Contains(sql, "state from gw_sessions") {
		// One statement reads the sessions and the rows that are open in them.
		sessions := int64(len(args[0].([]string)))
		q.rows.heads += sessions
		n -= sessions
	}
	if strings.Contains(sql, "gw_view_objects") {
		q.rows.objects += n
	}
}

func (q *historyTrace) take() historyRows {
	q.mu.Lock()
	defer q.mu.Unlock()
	rows := q.rows
	q.rows = historyRows{}
	return rows
}

func rss() (cur, peak int64) {
	raw, _ := os.ReadFile("/proc/self/status")
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "VmRSS:":
			cur = v
		case "VmHWM:":
			peak = v
		}
	}
	return cur, peak
}
