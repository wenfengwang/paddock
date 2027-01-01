// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/configapi"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// Commit is a commit of the developer's: files, or a version to revert.
type Commit struct {
	AgentID   string
	EventID   string
	Message   string
	Files     map[string][]byte
	Revert    string
	Parent    string
	Requester control.Requester
}

const maxMessage = 16 << 10

func (s *Service) Commit(ctx context.Context, r Commit) (*directory.Version, error) {
	switch {
	case r.Revert != "" && len(r.Files) > 0:
		return nil, apierror.Invalid("revert", "a commit has files or reverts another one, not both")
	case r.Revert == "" && len(r.Files) == 0:
		return nil, apierror.Invalid("files", "there is nothing to commit: give files, or a commit to revert")
	case r.Revert == "" && strings.TrimSpace(r.Message) == "":
		return nil, apierror.Invalid("message", "a commit with files needs a message")
	case len(r.Message) > maxMessage:
		return nil, apierror.Invalid("message", "a message has at most 16 KiB")
	}
	if err := control.CheckRequester(r.Requester); err != nil {
		return nil, err
	}
	var reverted *directory.Version
	if r.Revert != "" {
		var err error
		if reverted, err = s.Find(ctx, r.AgentID, "revert", r.Revert); err != nil {
			return nil, err
		}
		if strings.TrimSpace(r.Message) == "" {
			subject, _, _ := strings.Cut(reverted.Message, "\n")
			r.Message = fmt.Sprintf("Revert %q\n\nThis reverts commit %s.", subject, reverted.CommitID)
		}
	}
	return s.develop(ctx, r.AgentID, r.EventID, r.Requester, nil, func(ctx context.Context, repo *directory.Repo) (string, string, error) {
		live := repo.State.LiveCommit
		if r.Parent != "" && (len(r.Parent) < 7 || !strings.HasPrefix(live, r.Parent)) {
			return "", "", apierror.Conflict("behind",
				"parent is %s, and %s is live. Read what changed, then commit again on it", r.Parent, short(live))
		}
		if reverted == nil {
			tree, err := repo.Edit(ctx, live, r.Files)
			return tree, r.Message, err
		}
		tree, err := repo.Revert(ctx, reverted.CommitID, reverted.Previous, live)
		var c *directory.Conflict
		if errors.As(err, &c) {
			return "", "", apierror.Conflict("revert",
				"%s cannot be reverted on its own: a later commit changed the same place in %s",
				short(reverted.CommitID), strings.Join(c.Files, ", "))
		}
		return tree, r.Message, err
	})
}

// develop makes a commit of the developer's. When the event is in the log, a request that was cut has made it.
func (s *Service) develop(ctx context.Context, agentID, eventID string, by control.Requester, more composer,
	edit func(ctx context.Context, r *directory.Repo) (tree, message string, err error)) (*directory.Version, error) {
	var seq int64
	err := s.opts.Pool.QueryRow(ctx, `SELECT seq FROM gw_events WHERE agent_id = $1 AND id = $2`, agentID, eventID).Scan(&seq)
	if err == nil {
		e, err := eventstore.At(ctx, s.opts.Pool, agentID, seq)
		if err != nil {
			return nil, err
		}
		return directory.Find(ctx, s.opts.Pool, agentID, e.GetData().GetAgentCommitAccepted().GetCommit())
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("commits: look up the commit of an event: %w", err)
	}
	return s.accept(ctx, incoming{agentID: agentID, author: directory.ByDeveloper, actor: by.Actor, eventID: eventID,
		load: s.load(agentID), also: more, make: s.commitOnLive(directory.ByDeveloper, edit)})
}

func (s *Service) UpdateAgentConfig(ctx context.Context,
	r *svcv1.UpdateAgentConfigRequest) (*svcv1.UpdateAgentConfigResponse, error) {
	changes, err := configapi.Patch(r.GetPatch())
	if err != nil {
		return nil, err
	}
	by := control.Requester{Actor: r.GetRequester().GetActor()}
	if err := control.CheckRequester(by); err != nil {
		return nil, err
	}
	if !ids.Valid("evt", r.GetEventId()) {
		return nil, apierror.Invalid("event_id", "want an evt_ id minted by the caller")
	}
	var reset composer
	if r.GetResetSessions() {
		reset = func(ctx context.Context, tx pgx.Tx, accepted *corev1.Event) ([]*corev1.Event, error) {
			events, err := s.opts.Control.ResetSessions(ctx, tx, r.GetAgentId(), slices.Collect(maps.Keys(changes)), by)
			for _, e := range events {
				if accepted != nil {
					e.Cause = &accepted.Id
				}
			}
			return events, err
		}
	}
	v, err := s.develop(ctx, r.GetAgentId(), r.GetEventId(), by, reset, func(ctx context.Context, repo *directory.Repo) (string, string, error) {
		return editConfig(ctx, repo, repo.State.LiveCommit, "", changes)
	})
	if err != nil {
		return nil, err
	}
	return &svcv1.UpdateAgentConfigResponse{Commit: v.CommitID}, nil
}

func yamlNames(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		field, name, _ := strings.Cut(p, ".")
		if field = string((&corev1.Config{}).ProtoReflect().Descriptor().Fields().ByJSONName(field).Name()); field == "skills" {
			field = "skill"
		}
		out[i] = strings.TrimSpace(field + " " + name)
	}
	return out
}
