// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// ReportVersion takes what the daemon found out about a version with a
// session's settings: the model answers on it, or only on the last good one.
func (s *Service) ReportVersion(ctx context.Context, agentID string, r *linkv1.ReportVersionRequest) error {
	if !fullName.MatchString(r.GetCommit()) {
		return status.Error(codes.InvalidArgument, "commits: a report names its version by the full id")
	}
	session, err := s.ownSession(ctx, agentID, r.GetSessionId())
	if err != nil {
		return err
	}
	if session == "" {
		return status.Errorf(codes.InvalidArgument, "commits: the agent has no session %q", r.GetSessionId())
	}
	if r.GetError() == nil {
		return s.prove(ctx, agentID, r.GetCommit())
	}
	return s.rollBack(ctx, agentID, session, r.GetCommit(), r.GetError())
}

func (s *Service) prove(ctx context.Context, agentID, commit string) error {
	if err := control.Writable(ctx, s.opts.Pool, agentID); err != nil {
		return err
	}
	live, err := directory.Live(ctx, s.opts.Pool, agentID)
	if err != nil {
		return err
	}
	v, err := s.Find(ctx, agentID, "commit", commit)
	if err != nil {
		return err
	}
	later, err := directory.Since(ctx, s.opts.Pool, agentID, v.Number)
	if err != nil {
		return err
	}
	good := []string{v.CommitID}
	for _, l := range later {
		if startsAlike(v, l) {
			good = append(good, l.CommitID)
		}
	}
	return changes.BeginFunc(ctx, s.opts.Pool, func(tx *changes.Tx) error {
		tx.Tell(eventstore.AgentTopic(agentID))
		return directory.Prove(ctx, tx, agentID, live.CommitID, good)
	})
}

var rollsBack = regexp.MustCompile(`^Roll back to [0-9a-f]{7}: `)

func (s *Service) rollBack(ctx context.Context, agentID, session, failed string, failure *corev1.HarnessError) error {
	data := &corev1.AgentCommitRolledBackData{From: failed, SessionId: session, Error: failure}
	selfEdit := false
	_, err := s.accept(ctx, incoming{
		agentID: agentID, author: directory.ByPaddock, actor: byPaddock, eventID: ids.New("evt"), asked: true, failed: true,
		make: func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
			if r.State.LiveCommit != failed || r.State.GoodCommit == "" || r.State.GoodCommit == failed {
				return nil, errSame
			}
			good, err := r.Commit(ctx, r.State.GoodCommit)
			if err != nil {
				return nil, err
			}
			subject, _, _ := strings.Cut(good.Message, "\n")
			c, err := r.Create(ctx, directory.Draft{Tree: good.Tree, Parent: failed, Author: directory.ByPaddock, At: s.now(),
				Message: fmt.Sprintf("Roll back to %s: %s", short(good.ID), rollsBack.ReplaceAllString(subject, ""))})
			if err != nil {
				return nil, err
			}
			data.Commit, data.To, selfEdit = c.ID, good.ID, r.State.SelfEdit
			return c, nil
		},
		also: func(ctx context.Context, tx pgx.Tx, accepted *corev1.Event) ([]*corev1.Event, error) {
			if accepted == nil {
				return nil, nil
			}
			back := &corev1.Event{Id: ids.New("evt"), Cause: &accepted.Id, Data: &corev1.EventData{Data: &corev1.EventData_AgentCommitRolledBack{AgentCommitRolledBack: data}}}
			if !selfEdit {
				return []*corev1.Event{back}, nil
			}
			told, err := s.tellOfRollback(ctx, tx, agentID, back)
			return append([]*corev1.Event{back}, told...), err
		},
	})
	return err
}

// tellOfRollback is a notice for the agent when it lost a commit of its own. It goes to the session that made the last
// of them, or, when that one is gone, to the one that the report names.
func (s *Service) tellOfRollback(ctx context.Context, tx pgx.Tx, agentID string, back *corev1.Event) ([]*corev1.Event, error) {
	data := back.GetData().GetAgentCommitRolledBack()
	good, err := directory.Find(ctx, tx, agentID, data.To)
	if err != nil {
		return nil, err
	}
	lost, err := directory.Since(ctx, tx, agentID, good.Number)
	if err != nil {
		return nil, err
	}
	var sessions []string
	for _, v := range slices.Backward(lost) {
		if v.Author == directory.ByAgent {
			sessions = append(sessions, v.SessionID)
		}
	}
	if len(sessions) == 0 {
		return nil, nil
	}
	var to string
	err = tx.QueryRow(ctx, `SELECT session_id FROM gw_sessions WHERE agent_id = $1 AND NOT deleted AND session_id = ANY($2)
ORDER BY array_position($2, session_id) LIMIT 1`, agentID, append(sessions, data.SessionId)).Scan(&to)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("commits: find the session to tell of a rollback: %w", err)
	}
	m := &corev1.Message{Id: ids.New("msg"), Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{
		Reason: "version_start_failed", Text: rolledBackText(lost[len(lost)-1], data)}}}
	return []*corev1.Event{{SessionId: &to, Cause: &back.Id,
		Data: &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}}}, nil
}

func rolledBackText(failed *directory.Version, data *corev1.AgentCommitRolledBackData) string {
	message := data.Error.GetMessage()
	if !strings.HasPrefix(message, "Error:") {
		message = "Error: " + message
	}
	whose, then := "Your", ": fix it and commit again"
	if failed.Author != directory.ByAgent {
		whose, then = "The developer's", ", your commits in it too: commit those again, without what caused the error"
	}
	return fmt.Sprintf("[%s change %s %q did not start, so paddock went back to %s, the last version that did]\n%s\n"+
		"All of %[4]s..%[2]s is rolled back%[6]s.\nSee what it changed: git -C ~/.paddock log -p %[4]s..%[2]s",
		whose, short(data.From), title(failed.Message), short(data.To), message, then)
}
