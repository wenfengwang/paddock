// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const templateInterval = 10 * time.Minute

// FollowTemplate looks for a newer version of the agent's template, now and
// from time to time, until ctx ends.
func (s *Service) FollowTemplate(ctx context.Context, agentID string) {
	for {
		state, err := directory.ReadState(ctx, s.opts.Pool, agentID)
		if err == nil {
			if state.TemplateName == "" {
				return
			}
			err = s.checkTemplate(ctx, agentID, state)
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "commits: look for a new version of the template", "agent_id", agentID, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.templateInterval + rand.N(s.templateInterval/10)):
		}
	}
}

// checkTemplate adds the latest version of the template to the repository, and
// tells the agent of it.
func (s *Service) checkTemplate(ctx context.Context, agentID string, state *directory.State) error {
	release, err := s.opts.Api.GetLatestTemplate(ctx, &svcv1.GetLatestTemplateRequest{AgentId: agentID})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("commits: ask for the latest version of %s: %w", state.TemplateName, err)
	}
	if release.GetVersion() > latest(state) {
		if err := s.addTemplate(ctx, agentID, release); err != nil {
			return err
		}
		if state, err = directory.ReadState(ctx, s.opts.Pool, agentID); err != nil {
			return err
		}
	}
	version := latest(state)
	live, err := directory.Live(ctx, s.opts.Pool, agentID)
	if err != nil || !state.SelfEdit || live.TemplateVersion >= version {
		return err
	}
	if told, err := s.opts.Inbox.Notified(ctx, agentID, templateTag(version)); err != nil || told {
		return err
	}
	text, err := s.templateNotice(ctx, agentID, live.TemplateVersion, version)
	if err != nil {
		return err
	}
	return s.opts.Inbox.Notify(ctx, inbox.Notice{AgentID: agentID, Session: "template", Reason: "template_available", Key: templateTag(version), Text: text})
}

func latest(s *directory.State) int64 {
	return slices.Max(append(slices.Collect(maps.Keys(s.Templates)), 0))
}

func templateTag(version int64) string { return fmt.Sprintf("template-%d", version) }

func (s *Service) addTemplate(ctx context.Context, agentID string, release *svcv1.TemplateRelease) error {
	t, err := s.template(ctx, agentID, release)
	if err != nil {
		return err
	}
	return s.opts.Control.Prepared(ctx, agentID, func() (func(tx *eventstore.Tx) error, error) {
		if err := control.Writable(ctx, s.opts.Pool, agentID); err != nil {
			return nil, err
		}
		data := &corev1.AgentTemplateAvailableData{Version: t.Version}
		if t.Message != "" {
			data.Message = &t.Message
		}
		var pack *directory.Pack
		if err := s.opts.Directory.Do(ctx, agentID, func(r *directory.Repo) error {
			if latest(r.State) >= t.Version {
				return nil
			}
			c, err := r.Template(ctx, *t)
			if err != nil {
				return err
			}
			if pack, err = r.Pack(ctx, c.ID); err != nil {
				return err
			}
			if pack == nil {
				return fmt.Errorf("commits: the repository already has %s, version %d, without its tag", t.Name, t.Version)
			}
			data.Commit, pack.Templates = c.ID, map[int64]string{t.Version: c.ID}
			return nil
		}); err != nil {
			return nil, err
		}
		return func(tx *eventstore.Tx) error {
			if err := control.Writable(ctx, tx, agentID); err != nil || pack == nil {
				return err
			}
			if err := tx.Append(ctx, &corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentTemplateAvailable{AgentTemplateAvailable: data}}}); err != nil {
				return err
			}
			return directory.AddPack(ctx, tx, agentID, pack)
		}, nil
	})
}

func (s *Service) templateNotice(ctx context.Context, agentID string, has, version int64) (string, error) {
	var b strings.Builder
	err := s.opts.Directory.Do(ctx, agentID, func(r *directory.Repo) error {
		b.Reset()
		is := r.State.Templates[version]
		c, err := r.Commit(ctx, is)
		if err != nil {
			return err
		}
		stat, err := r.Stat(ctx, r.State.Templates[has], is)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "[Template %s has version %d. You have version %d]\n", r.State.TemplateName, version, has)
		if _, message, _ := strings.Cut(c.Message, "\n\n"); message != "" {
			fmt.Fprintln(&b, message)
		}
		for _, line := range stat {
			fmt.Fprintf(&b, " %s\n", line)
		}
		fmt.Fprintf(&b, "Details: git -C ~/.paddock diff %s %s\n"+
			"Whether and how to follow is up to you. You have version %d once %[2]s is in your history, as after git -C ~/.paddock merge %[2]s.",
			templateTag(has), templateTag(version), version)
		return nil
	})
	return b.String(), err
}
