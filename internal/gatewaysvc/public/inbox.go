// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"slices"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Server) ListInboxEntries(ctx context.Context,
	in *publicv1.ListInboxEntriesRequest) (*publicv1.InboxEntryPage, error) {
	after, err := route.After(in.GetCursor(), paging.Key{})
	if err != nil {
		return nil, err
	}
	entries, err := s.Inbox.Entries(ctx, s.Pool, in.GetAgentId())
	if err != nil {
		return nil, err
	}
	entries = slices.DeleteFunc(entries, func(e *publicv1.InboxEntry) bool { return e.GetName() <= after.K })
	page := &publicv1.InboxEntryPage{}
	page.Data, page.NextCursor = paging.Trim(entries, int(in.GetLimit()),
		func(e *publicv1.InboxEntry) paging.Key { return paging.Key{K: e.GetName()} })
	return page, nil
}

// number is the place in a list whose rows are numbered, the highest first.
type number struct {
	N int64 `json:"n"`
}

func (s *Server) ListInboxEvents(ctx context.Context,
	in *publicv1.ListInboxEventsRequest) (*publicv1.InboxEventPage, error) {
	before, err := route.After(in.GetCursor(), number{})
	if err != nil {
		return nil, err
	}
	limit := int(in.GetLimit())
	events, err := s.Inbox.Events(ctx, s.Pool, inbox.EventQuery{AgentID: in.GetAgentId(), Name: in.GetName(),
		Status: in.GetStatus(), Before: before.N, Limit: limit + 1})
	if err != nil {
		return nil, err
	}
	page := &publicv1.InboxEventPage{}
	page.Data, page.NextCursor = paging.Trim(events, limit,
		func(e *publicv1.InboxEvent) number { return number{e.GetNumber()} })
	return page, nil
}

func (s *Server) RerunInbox(ctx context.Context,
	in *publicv1.RerunInboxAgentRequest) (*publicv1.InboxEventList, error) {
	c, b := route.Of(ctx), in.GetBody()
	if b.Event != nil && b.GetEvent() < 1 {
		return nil, apierror.Invalid("event", "an event's number starts at 1")
	}
	queued, err := s.Inbox.In(c.Tx).RerunEvents(ctx, c.Agent, in.GetName(), b.GetEvent())
	return &publicv1.InboxEventList{Data: queued}, err
}
