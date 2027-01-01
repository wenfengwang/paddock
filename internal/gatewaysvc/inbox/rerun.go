// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"net/http"
	"strings"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Rerun runs events of an entry again for the agent's tool, which waits for them. The same request gets the
// same answer.
func (s *Service) Rerun(ctx context.Context, agentID string,
	r *linkv1.RerunInboxRequest) (*linkv1.RerunInboxResponse, error) {
	resp := &linkv1.RerunInboxResponse{}
	err := s.change(ctx, agentID, func(b *box) (err error) {
		events := b.find(`name = $2 AND rerun_request = $3 ORDER BY number`, r.GetName(), r.GetRequestId())
		if len(events) == 0 {
			if events, err = b.rerun(r.GetName(), r.GetNumber()); err == nil && len(events) == 0 {
				err = apierror.Invalid("event", "inbox %s has no failed events", r.GetName())
			}
			until := b.now.Add(awaitedFor)
			for _, e := range events {
				e.RerunRequest, e.RerunRun, e.AwaitedUntil = &r.RequestId, new(e.ref().Run), &until
			}
		}
		for _, e := range events {
			resp.Reruns = append(resp.Reruns, &linkv1.InboxRunRef{Name: e.Name, Number: e.Number, Run: *e.RerunRun})
		}
		return err
	})
	if no, ok := apierror.Of(err); ok && no.Status < http.StatusInternalServerError {
		return &linkv1.RerunInboxResponse{Error: no.Message}, nil
	}
	return resp, err
}

// RerunEvents runs an event of an entry again, or with number 0 all that failed, and returns those that wait
// for it now.
func (s *Service) RerunEvents(ctx context.Context, agentID, name string, number int64) ([]*publicv1.InboxEvent, error) {
	var queued []*publicv1.InboxEvent
	err := s.change(ctx, agentID, func(b *box) error {
		events, err := b.rerun(name, number)
		for _, e := range events {
			queued = append(queued, e.public())
		}
		b.wakes()
		return err
	})
	return queued, err
}

// rerun queues an event of an entry again, or with number 0 all that failed.
func (b *box) rerun(name string, number int64) ([]*event, error) {
	e, err := b.entry(name)
	if err != nil {
		return nil, err
	}
	if number == 0 {
		if waiting := b.waiting(name); e.Kind == schedule && len(waiting) > 0 &&
			waiting[len(waiting)-1].Status == queuedEvent {
			return nil, nil
		}
		return b.retry(e, nil), nil
	}
	ev := b.event(name, number)
	switch {
	case ev == nil:
		return nil, apierror.NotFound("inbox %s has no event %06d", name, number)
	case ev.Question:
		return nil, apierror.Invalid("event", "event %06d of inbox %s was a GET or OPTIONS request, which runs once",
			number, name)
	case ev.Status == droppedEvent:
		return nil, apierror.Invalid("event", "event %06d of inbox %s was dropped, and its request with it", number,
			name)
	case ev.Status != queuedEvent && ev.Status != runningEvent:
		ev.again(nil)
	}
	return []*event{ev}, nil
}

// entry returns an entry that the live version lists.
func (b *box) entry(name string) (*entry, error) {
	var names []string
	for _, e := range b.list() {
		if e.Name == name {
			return e, nil
		}
		names = append(names, e.Name)
	}
	list := "This agent has none"
	if len(names) > 0 {
		list = "Entries: " + strings.Join(names, ", ")
	}
	return nil, apierror.NotFound("there is no inbox entry %s. %s", clean(name, 100), list)
}
