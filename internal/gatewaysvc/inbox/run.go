// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const answerKept = 5 * time.Second

// Connected takes over what a daemon says when it connects: which runs it still has, and whether its sandbox is a fresh one.
func (s *Service) Connected(ctx context.Context, tx pgx.Tx, agentID string, runs []*linkv1.InboxRunRef, fresh bool) error {
	b := s.open(ctx, tx, agentID)
	if fresh {
		for _, e := range b.all() {
			e.Loaded, e.Connected = false, false
		}
	}
	for _, e := range b.find(`status = 'running'`) {
		if !slices.ContainsFunc(runs, func(r *linkv1.InboxRunRef) bool { return proto.Equal(r, e.ref()) }) {
			e.again(nil)
		}
	}
	return b.save(tx)
}

type connection struct {
	agentID string
	epoch   int64
	heard   time.Time
	send    func(*linkv1.GatewayFrame) bool
}

func (s *Service) Serve(ctx context.Context, agentID string, epoch int64, heard time.Time, send func(*linkv1.GatewayFrame) bool) error {
	c := connection{agentID: agentID, epoch: epoch, heard: heard, send: send}
	told := s.opts.Store.Log(agentID).Signal(ctx)
	f := s.newFeed(c)
	tick := time.NewTicker(s.opts.Poll)
	defer tick.Stop()
	for {
		a, err := projection.ReadAgent(ctx, s.opts.Pool, c.agentID)
		if err != nil || a == nil {
			return cmp.Or(err, projection.ErrNotFound)
		}
		var later <-chan time.Time
		if !a.Paused {
			if err := s.dispatch(ctx, c); err != nil {
				return err
			}
			if later, err = f.push(ctx); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-told:
		case <-tick.C:
		case <-later:
		}
	}
}

// runnable selects the events of an agent that can run now: one of each entry at a time, first those that run again, and
// at most $2 of all entries. Questions do not wait for the others and have as many places of their own.
const runnable = `(name, number) IN (WITH able AS (
  SELECT e.* FROM gw_inbox_events e JOIN gw_inbox_entries n USING (agent_id, name)
  WHERE e.agent_id = $1 AND e.status IN ('queued', 'running') AND n.status <> 'removed' AND (n.kind <> '' OR n.load_error <> '')
), next AS (
  SELECT DISTINCT ON (name) name, number, received_at FROM able a WHERE status = 'queued' AND NOT question
    AND NOT EXISTS (SELECT 1 FROM gw_inbox_events r WHERE r.agent_id = $1 AND r.name = a.name AND r.status = 'running' AND NOT r.question)
  ORDER BY name, run = 0, number
)
(SELECT name, number FROM next ORDER BY received_at, name
  LIMIT greatest(0, $2 - (SELECT count(*) FROM gw_inbox_events WHERE agent_id = $1 AND status = 'running' AND NOT question)))
UNION ALL
(SELECT name, number FROM able WHERE status = 'queued' AND question ORDER BY received_at, name
  LIMIT greatest(0, $2 - (SELECT count(*) FROM gw_inbox_events WHERE agent_id = $1 AND status = 'running' AND question))))`

func (s *Service) dispatch(ctx context.Context, c connection) error {
	var any bool
	if err := s.opts.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gw_inbox_events WHERE agent_id = $1 AND `+runnable+`)`, c.agentID, maxRunning).Scan(&any); err != nil {
		return fmt.Errorf("inbox: find what can run: %w", err)
	}
	if !any {
		return nil
	}
	var runs []*linkv1.InboxEvent
	if err := s.changeAt(ctx, c.agentID, &c.epoch, func(b *box) error {
		a, err := projection.ReadAgent(ctx, b.q, b.agentID)
		live := b.directory().Live
		if err != nil || a.Paused || live == "" {
			return err
		}
		for _, e := range b.find(runnable, maxRunning) {
			e.Status, e.Run, e.CommitID, e.Result = runningEvent, e.Run+1, &live, nil
			run, err := b.input(e)
			if err != nil {
				return err
			}
			runs = append(runs, run)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, r := range runs {
		if !c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_InboxEvent{InboxEvent: r}}) {
			return ctx.Err()
		}
	}
	return nil
}

func (b *box) input(e *event) (*linkv1.InboxEvent, error) {
	run := &linkv1.InboxEvent{Ref: e.ref(), Commit: *e.CommitID, Question: e.Question, ReceivedAt: corejson.FormatTime(e.ReceivedAt)}
	if e.ScheduledAt != nil {
		run.Input = &linkv1.InboxEvent_Tick{Tick: &linkv1.InboxTick{ScheduledAt: corejson.FormatTime(*e.ScheduledAt)}}
		return run, nil
	}
	var head, body []byte
	r := &linkv1.InboxRequest{}
	err := b.q.QueryRow(b.ctx, `SELECT request, body FROM gw_inbox_events WHERE agent_id = $1 AND name = $2 AND number = $3`, b.agentID, e.Name, e.Number).Scan(&head, &body)
	if err == nil {
		err = proto.Unmarshal(head, r)
	}
	if err != nil {
		return nil, fmt.Errorf("inbox: read the request of %s %d: %w", e.Name, e.Number, err)
	}
	// An event that was done has no request any more.
	if head != nil {
		r.Body, run.Input = body, &linkv1.InboxEvent_Request{Request: r}
	}
	return run, nil
}

// FinishRun takes the result of a run. A result that comes twice gets the answer that the first one got.
func (s *Service) FinishRun(ctx context.Context, agentID string, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	change := s.change
	if len(r.GetMessages()) > 0 {
		change = s.send
	}
	var answer *linkv1.FinishInboxRunResponse
	err := change(ctx, agentID, func(b *box) (err error) {
		e := b.event(r.GetRef().GetName(), r.GetRef().GetNumber())
		switch {
		case e == nil || e.Run != r.GetRef().GetRun():
		case e.Status == runningEvent:
			answer, err = b.finish(e, r)
		case e.Result != nil:
			answer = e.Result.Answer
		}
		return err
	})
	if gone(err) || (err == nil && answer == nil) {
		return &linkv1.FinishInboxRunResponse{Stale: true}, nil
	}
	return answer, err
}

func (b *box) finish(e *event, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	id := ids.New("evt")
	b.cause = &id
	res := &result{DurationMs: r.GetDurationMs(), Error: failureOf(r), Answer: &linkv1.FinishInboxRunResponse{}}
	if resp := r.GetResponse(); resp != nil {
		res.HTTPStatus = &resp.Status
	}
	if res.Error == nil {
		var err error
		if res.Answer.Deliveries, err = b.deliver(e.Name, r.GetMessages()); err != nil {
			problem := refusal(err)
			if problem == "" {
				return nil, err
			}
			res.Error, b.said, b.after = &corev1.InboxError{Message: problem}, nil, nil
		}
	}
	for _, d := range res.Answer.Deliveries {
		if !d.Duplicate && !slices.Contains(res.SessionIDs, d.SessionId) {
			res.SessionIDs = append(res.SessionIDs, d.SessionId)
		}
	}
	if res.Error != nil && r.GetError() == nil {
		res.Answer.Error = res.Error.GetMessage()
	}
	e.Status, e.CommitID, e.EndedAt, e.EndedEvent, e.Result = doneEvent, &r.Commit, &b.now, &id, res
	ended := &corev1.EventData{Data: &corev1.EventData_AgentInboxHandled{AgentInboxHandled: &corev1.AgentInboxHandledData{Name: e.Name, Number: e.Number,
		Run: e.Run, Commit: r.GetCommit(), DurationMs: r.GetDurationMs(), SessionIds: res.SessionIDs, HttpStatus: res.HTTPStatus}}}
	if res.Error != nil {
		e.Status = failedEvent
		ended = &corev1.EventData{Data: &corev1.EventData_AgentInboxFailed{AgentInboxFailed: &corev1.AgentInboxFailedData{Name: e.Name, Number: e.Number,
			Run: e.Run, Commit: r.GetCommit(), DurationMs: r.GetDurationMs(), Error: res.Error}}}
	}
	messages := b.said
	b.said, b.cause = nil, e.ReceivedEvent
	b.say(&corev1.Event{Id: id, Data: ended})
	b.cause = &id
	if !e.Question {
		b.place(e)
	}
	b.said = append(b.said, messages...)
	if resp := r.GetResponse(); res.Error == nil && resp != nil && b.now.Sub(e.ReceivedAt) < answerKept {
		raw, err := proto.Marshal(resp)
		if err != nil {
			return nil, fmt.Errorf("inbox: encode a response: %w", err)
		}
		b.exec(`UPDATE gw_inbox_events SET response = $4 WHERE agent_id = $1 AND name = $2 AND number = $3`, b.agentID, e.Name, e.Number, raw)
	}
	return res.Answer, nil
}

// place decides what a run that ended means for its event and its entry.
func (b *box) place(ev *event) {
	e := b.all(ev.Name)[ev.Name]
	if e == nil {
		return
	}
	newer := e.Kind == schedule && slices.ContainsFunc(b.waiting(ev.Name), func(w *event) bool { return w.Number > ev.Number && w.Status == queuedEvent })
	switch {
	case ev.Status != failedEvent:
	case e.listed() && b.follows(e.CommitID, *ev.CommitID):
		if newer {
			b.drop([]*event{ev}, "superseded")
		} else {
			ev.again(nil)
		}
	case ev.AwaitedUntil != nil && b.now.Before(*ev.AwaitedUntil):
		e.told(b.now)
	default:
		e.tell(b.now)
	}
	if e.Status == open && e.Kind == schedule && e.NextRunAt == nil && !newer && ev.Status != queuedEvent {
		e.Status = closed
		b.close(e.Name, "finished")
	}
}

// follows says whether a commit went live after another one.
func (b *box) follows(commit, other string) (yes bool) {
	b.fail(b.q.QueryRow(b.ctx, `SELECT EXISTS (SELECT 1 FROM gw_agent_commits c JOIN gw_agent_commits o USING (agent_id)
WHERE agent_id = $1 AND c.commit_id = $2 AND o.commit_id = $3 AND c.number > o.number)`, b.agentID, commit, other).Scan(&yes))
	return yes
}

func failureOf(r *linkv1.FinishInboxRunRequest) *corev1.InboxError {
	if e := r.GetError(); e != nil {
		out := &corev1.InboxError{Message: oneLine(e.GetMessage())}
		if out.Message == "" {
			out.Message = "the function failed without an error message"
		}
		if e.GetFile() != "" {
			out.File, out.Line, out.Column = &e.File, &e.Line, &e.Column
		}
		return out
	}
	problem := unsendable(r.GetResponse())
	if n := len(r.GetMessages()); problem == "" && n > maxMessages {
		problem = fmt.Sprintf("the function sent %d messages; a run sends at most %d", n, maxMessages)
	}
	for _, m := range r.GetMessages() {
		if problem == "" && len(m.GetText()) > maxMessage {
			problem = fmt.Sprintf("the message to %s has %d bytes; at most %d are allowed", m.GetSession(), len(m.GetText()), maxMessage)
		}
	}
	if problem == "" {
		return nil
	}
	return &corev1.InboxError{Message: problem}
}
