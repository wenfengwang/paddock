// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

type Options struct {
	Store     *eventstore.Store
	Pool      *pgxpool.Pool
	Purge     []Purge
	Facts     Facts
	Lifecycle Lifecycle
}

// Purge deletes what a package of the gateway has of an agent.
type Purge = func(ctx context.Context, tx pgx.Tx, agentID string) error

type Facts interface {
	SandboxStates(ctx context.Context, agentIDs []string) (map[string]string, error)
	Holds(ctx context.Context, agentID string) *corev1.StringList
}

type Lifecycle interface {
	Wake(ctx context.Context, agentID, trigger, cause string)
}

type Service struct{ Options }

func New(opts Options) *Service { return &Service{opts} }

// In is the service in a transaction of the caller's, for a change that belongs to more than itself. What git does
// before a change is not for it.
func (s *Service) In(tx *changes.Tx) *Service {
	in := *s
	in.Store = s.Store.In(tx)
	return &in
}

type Requester struct {
	Actor *corev1.Actor
}

var (
	ErrNotFound   = error(apierror.NotFound("no such agent, session or question"))
	ErrNotDeleted = status.Error(codes.FailedPrecondition, "control: the agent is not deleted")
	ErrNotPending = error(apierror.Conflict("question_not_pending",
		"the question request was answered already, or its turn ended"))
	// ErrMessageIDExists is the error of an answer whose message id is
	// already in the agent's log for something else.
	ErrMessageIDExists = error(apierror.Conflict("message_id_exists",
		"the message id is already in the agent's log, for another send"))
)

const attempts = 16

// Change changes an agent in one transaction, which holds its log.
func (s *Service) Change(ctx context.Context, agentID string, do func(tx *eventstore.Tx) error) error {
	err := s.Store.Log(agentID).Change(ctx, do)
	if errors.Is(err, eventstore.ErrDeleted) {
		err = noAgent(agentID)
	}
	return err
}

// Prepared is Change for what git has to do first: that takes long, and is not done while the log is held. When another
// version went live meanwhile, both are done again.
func (s *Service) Prepared(ctx context.Context, agentID string,
	prepare func() (func(tx *eventstore.Tx) error, error)) error {
	for tries := 1; ; tries++ {
		do, err := prepare()
		if err == nil {
			err = s.Change(ctx, agentID, do)
		}
		if tries == attempts || !errors.Is(err, directory.ErrStale) {
			return err
		}
	}
}

func noAgent(agentID string) error {
	return fmt.Errorf("%w: %w", apierror.NotFound("no agent %s", agentID), ErrNotFound)
}

// append runs do, which appends the event, unless the log has it already: sent again, an event has the same
// offset. It is 0 when nothing had to change.
func (s *Service) append(ctx context.Context, agentID string, ev *corev1.Event,
	do func(tx *eventstore.Tx) error) (int64, error) {
	if err := checkEvent(ev); err != nil {
		return 0, err
	}
	err := s.Change(ctx, agentID, func(tx *eventstore.Tx) error {
		if known, err := tx.Repeated(ctx, ev); err != nil || known {
			return err
		}
		if err := Writable(ctx, tx, agentID); err != nil {
			return err
		}
		return do(tx)
	})
	return ev.Seq, err
}

func checkEvent(ev *corev1.Event) error {
	if !ids.Valid("evt", ev.Id) {
		return apierror.Invalid("event_id", "want an evt_ id minted by the caller, got %q", ev.Id)
	}
	return CheckRequester(Requester{Actor: ev.Actor})
}

func CheckRequester(r Requester) error {
	if t := r.Actor.GetKind(); t != "user" && t != "service" {
		return apierror.Invalid("requester.actor", "want a user or service actor, got %q", t)
	}
	return nil
}

type agentRow struct {
	metadata *structpb.Struct
	harness  string
	config   *corev1.Config
}

func readAgent(ctx context.Context, q projection.Querier, agentID string) (*agentRow, error) {
	has, err := projection.ReadAgent(ctx, q, agentID)
	if err != nil || !has.Live() {
		return nil, cmp.Or(err, noAgent(agentID))
	}
	a := &agentRow{metadata: has.Metadata, config: &corev1.Config{}}
	live, err := directory.Live(ctx, q, agentID)
	if errors.Is(err, directory.ErrNotFound) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	if live.Definition.Config != nil {
		a.config = live.Definition.Config
	}
	a.harness = live.Definition.Harness
	return a, nil
}

// Writable says why an agent takes no change: there is none, or it waits for its fork's copy.
func Writable(ctx context.Context, q projection.Querier, agentID string) error {
	var live, pending bool
	err := q.QueryRow(ctx, `SELECT NOT s.deleted, coalesce(l.pending, false) FROM gw_agent_state s LEFT JOIN gw_agents l USING (agent_id) WHERE agent_id = $1`, agentID).
		Scan(&live, &pending)
	switch {
	case errors.Is(err, pgx.ErrNoRows), err == nil && !live:
		return noAgent(agentID)
	case err != nil:
		return fmt.Errorf("control: read agent %s: %w", agentID, err)
	case pending:
		return eventstore.ErrPending
	}
	return nil
}

func liveSession(ctx context.Context, q projection.Querier, agentID, sessionID string) (*projection.Session, error) {
	sess, err := projection.ReadSession(ctx, q, sessionID)
	if err == nil && (sess == nil || sess.AgentID != agentID || sess.Deleted) {
		err = fmt.Errorf("%w: session %s", ErrNotFound, sessionID)
	}
	return sess, err
}
