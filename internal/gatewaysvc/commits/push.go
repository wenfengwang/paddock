// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var (
	byAgent  = &corev1.Actor{Kind: "agent"}
	fullName = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// known is a commit that was live before, so there is nothing to decide.
type known struct{ version *directory.Version }

func (k *known) Error() string { return "commits: " + k.version.CommitID + " was live before" }

// Push answers live: false or InvalidArgument only for what pushing again
// does not change: on any other error the daemon pushes again.
func (s *Service) Push(ctx context.Context, agentID string, c *linkv1.PushCommit, pack io.Reader) (*linkv1.PushCommitResponse, error) {
	if !fullName.MatchString(c.GetCommit()) {
		return nil, status.Error(codes.InvalidArgument, "commits: a push names its commit by the full id")
	}
	session, err := s.ownSession(ctx, agentID, c.GetSessionId())
	if err != nil {
		return nil, err
	}
	v, err := s.push(ctx, agentID, session, c, pack)
	var before *known
	var no *Refused
	switch {
	case err == nil:
		return v.Answer, nil
	case errors.As(err, &before):
		return before.version.Answer, nil
	case errors.As(err, &no):
		if err = s.reject(ctx, agentID, session, c.GetCommit(), no.Reasons); err == nil {
			return &linkv1.PushCommitResponse{Lines: no.Reasons}, nil
		}
	}
	if errors.Is(err, control.ErrNotFound) {
		return nil, status.Error(codes.InvalidArgument, "commits: there is no such agent")
	}
	return nil, err
}

func (s *Service) push(ctx context.Context, agentID, session string, c *linkv1.PushCommit, pack io.Reader) (*directory.Version, error) {
	if err := control.Writable(ctx, s.opts.Pool, agentID); err != nil {
		return nil, err
	}
	state, err := directory.ReadState(ctx, s.opts.Pool, agentID)
	if err != nil {
		return nil, err
	}
	if err := s.decided(ctx, agentID, c, state); err != nil {
		return nil, err
	}
	upload, err := s.opts.Directory.Receive(pack)
	if err != nil {
		return nil, asRefused(err)
	}
	defer upload.Close()
	return s.accept(ctx, incoming{
		agentID: agentID, author: directory.ByAgent, actor: byAgent, eventID: ids.New("evt"), session: session, loaded: c.GetLoaded(),
		make: func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
			if err := s.decided(ctx, agentID, c, r.State); err != nil {
				return nil, err
			}
			commit, err := r.Take(ctx, c.GetCommit(), upload)
			if err != nil {
				return nil, err
			}
			follows, err := r.Descends(ctx, commit.ID, r.State.LiveCommit)
			if err != nil {
				return nil, err
			}
			if !follows {
				return nil, s.outOfOrder(ctx, agentID, c, r.State.LiveCommit)
			}
			return commit, nil
		},
	})
}

func (s *Service) outOfOrder(ctx context.Context, agentID string, c *linkv1.PushCommit, live string) error {
	if c.GetRewound() == live {
		return refused(leftBehind, short(live))
	}
	v, err := directory.Find(ctx, s.opts.Pool, agentID, live)
	if err != nil {
		return err
	}
	text := behind
	if v.Author == directory.ByDeveloper {
		text = behindTheirs
	}
	return refused(text, short(live), title(v.Message))
}

func (s *Service) decided(ctx context.Context, agentID string, c *linkv1.PushCommit, state *directory.State) error {
	v, err := directory.Find(ctx, s.opts.Pool, agentID, c.GetCommit())
	was := err == nil
	switch {
	case err != nil && !errors.Is(err, directory.ErrNotFound):
		return err
	case was && (v.CommitID == state.LiveCommit || c.GetRewound() == ""):
		return &known{version: v}
	case !state.SelfEdit:
		return refused(selfEditOff)
	case was:
		return s.outOfOrder(ctx, agentID, c, state.LiveCommit)
	}
	return nil
}

func (s *Service) ownSession(ctx context.Context, agentID, sessionID string) (string, error) {
	if sessionID == "" {
		return "", nil
	}
	var own bool
	if err := s.opts.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gw_sessions WHERE session_id = $1 AND agent_id = $2)`, sessionID, agentID).Scan(&own); err != nil {
		return "", fmt.Errorf("commits: look up the session %s: %w", sessionID, err)
	}
	if !own {
		return "", nil
	}
	return sessionID, nil
}

func (s *Service) reject(ctx context.Context, agentID, session, commit string, reasons []string) error {
	data := &corev1.AgentCommitRejectedData{Commit: commit, Reasons: reasons}
	if session != "" {
		data.SessionId = &session
	}
	// The same refusal of the same commit is one event, however often a lost
	// answer makes the daemon push it.
	ev := &corev1.Event{Id: ids.Of("evt", append([]string{agentID, commit}, reasons...)...), Actor: byAgent,
		Data: &corev1.EventData{Data: &corev1.EventData_AgentCommitRejected{AgentCommitRejected: data}}}
	return s.opts.Control.Change(ctx, agentID, func(tx *eventstore.Tx) error {
		if known, err := tx.Repeated(ctx, ev); err != nil || known {
			return err
		}
		if err := control.Writable(ctx, tx, agentID); err != nil {
			return err
		}
		return tx.Append(ctx, ev)
	})
}

func (s *Service) Packs(ctx context.Context, agentID string, after int64, send func(*linkv1.PackPart) error) error {
	return directory.SendPacks(ctx, s.opts.Pool, agentID, after, func(number int64, part []byte, last bool) error {
		return send(&linkv1.PackPart{Number: number, Data: part, Last: last})
	})
}
