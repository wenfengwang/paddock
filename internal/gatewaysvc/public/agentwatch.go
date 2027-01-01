// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// statePoll is how often a stream looks at what no event says.
var statePoll = 20 * time.Second

func changesAgent(typ string) bool {
	return strings.HasPrefix(typ, "agent.sandbox.") || typ == "agent.template.available" ||
		typ == "agent.commit.accepted" || typ == "agent.metadata.updated"
}

// WatchAgent sends the agent, and the markers of what happened to it.
func (s *Server) WatchAgent(in *publicv1.WatchAgentRequest, out stream[publicv1.AgentWatchFrame]) error {
	ctx, id := out.Context(), in.GetAgentId()
	log := s.Store.Log(id)
	events, others := log.Signal(ctx), log.AgentSignal(ctx)
	head, err := log.Head(ctx)
	if err != nil {
		return err
	}
	since, err := resume(in.Since, head.Offset, head.Offset, "watch", id)
	if err != nil {
		return err
	}
	read := func(ctx context.Context) (*publicv1.Agent, error) {
		return s.Api.GetAgent(ctx, &svcv1.GetAgentRequest{AgentId: id})
	}
	shown, err := read(ctx)
	if err != nil {
		return err
	}
	at := log.Follow(since, eventstore.Filter{AgentLevelAfter: new(int64)})
	here := func() *publicv1.Cursor { return Cursor(at.At, "watch", id) }
	stale := false
	agent := func(ctx context.Context) (bool, error) {
		now, err := read(ctx)
		if stale = err != nil; stale {
			s.Logger.WarnContext(ctx, "public: read the agent", "agent_id", id, "error", err)
			return false, nil
		}
		if proto.Equal(now, shown) {
			return false, nil
		}
		shown = now
		return false, send(out, &publicv1.AgentWatchFrameAgent{Agent: now, Cursor: here()})
	}
	next := func(ctx context.Context) (bool, error) {
		items, more, err := at.Look(ctx)
		if err != nil {
			return false, err
		}
		for _, it := range items {
			if it.Event == nil {
				continue
			}
			if ends("", it.Event) {
				return false, eventstore.ErrDeleted
			}
			stale = stale || changesAgent(it.Event.Type)
			if m, ok := view.AgentMarker(it.Event); ok {
				if err := send(out, &publicv1.AgentWatchFrameMarker{Marker: m, Cursor: Cursor(it.Event.Seq, "watch", id)}); err != nil {
					return false, err
				}
			}
		}
		if more || !stale {
			return more, nil
		}
		return agent(ctx)
	}
	synced := func(context.Context) (bool, error) {
		return false, send(out, &publicv1.AgentWatchFrameSynced{Cursor: here()})
	}
	first := []look{func(context.Context) (bool, error) {
		return false, send(out, &publicv1.AgentWatchFrameSnapshot{Agent: shown, Cursor: here()})
	}, synced}
	if in.Since != nil {
		shown, first = nil, []look{next, agent, synced}
	}
	return watch(out, first, told(events, s.Poll, next), told(others, statePoll, agent))
}
