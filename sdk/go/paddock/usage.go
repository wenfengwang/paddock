// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// UsageGroup is a field that usage splits by.
type UsageGroup string

const (
	UsageGroupAgent    UsageGroup = "agent"
	UsageGroupSession  UsageGroup = "session"
	UsageGroupProvider UsageGroup = "provider"
	UsageGroupModel    UsageGroup = "model"
	UsageGroupMode     UsageGroup = "mode"
)

// UsageQuery asks for usage, which is kept by the minute: From and To are
// widened to whole minutes. A zero From reads from the first usage, a zero To
// until now. Bucket cuts the period by "hour" or "day", both UTC, and Group
// names the fields to split by. With neither the answer is one row, the total.
type UsageQuery struct {
	From   time.Time
	To     time.Time
	Bucket string
	Group  []UsageGroup
}

func (u UsageQuery) query() url.Values {
	q := url.Values{}
	if !u.From.IsZero() {
		q.Set("from", u.From.UTC().Format(time.RFC3339Nano))
	}
	if !u.To.IsZero() {
		q.Set("to", u.To.UTC().Format(time.RFC3339Nano))
	}
	addQuery(q, "bucket", u.Bucket)
	addEach(q, "group", u.Group)
	return q
}

// ProjectUsageQuery asks for a project's usage. Agents keeps only those
// agents' usage, and is refused before sending when it is empty and not nil.
type ProjectUsageQuery struct {
	UsageQuery
	Agents []string
}

// Usage reads what the session's model calls used, which is there after the
// session is deleted too. A client token needs the grant usage:read.
func (h *SessionHandle) Usage(ctx context.Context, query UsageQuery) (*UsageRows, error) {
	return call[UsageRows](ctx, h.t, request{method: http.MethodGet, path: h.at("usage"), query: query.query()}, nil)
}

// Usage reads what the agent's model calls and its sandbox used. A client
// token needs the grant usage:read and may not be narrowed to a session.
func (h *AgentHandle) Usage(ctx context.Context, query UsageQuery) (*UsageRows, error) {
	return call[UsageRows](ctx, h.t, request{method: http.MethodGet, path: h.at("usage"), query: query.query()}, nil)
}

// Usage reads what the project's agents used, deleted ones included. It needs
// a deployment credential.
func (h *ProjectHandle) Usage(ctx context.Context, query ProjectUsageQuery) (*UsageRows, error) {
	if query.Agents != nil && len(query.Agents) == 0 {
		return nil, inputError("agents", "name at least one agent, or leave Agents nil for every agent of the project")
	}
	q := query.query()
	addEach(q, "agent", query.Agents)
	return call[UsageRows](ctx, h.t, request{method: http.MethodGet, path: h.at("usage"), query: q}, nil)
}
