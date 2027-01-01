// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"errors"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (s *Service) Live(ctx context.Context, q projection.Querier, agentID string) (*linkv1.AgentLive, error) {
	state, err := directory.ReadState(ctx, q, agentID)
	if err != nil {
		return nil, err
	}
	live, err := directory.Find(ctx, q, agentID, state.LiveCommit)
	if errors.Is(err, directory.ErrNotFound) {
		return nil, projection.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := &linkv1.AgentLive{Live: version(live), SelfEdit: state.SelfEdit, Packs: state.LastPack}
	if out.Live.Inbox, err = s.opts.Inbox.VersionEntries(ctx, q, agentID); err != nil {
		return nil, err
	}
	if state.GoodCommit != "" {
		good := live
		if state.GoodCommit != live.CommitID {
			if good, err = directory.Find(ctx, q, agentID, state.GoodCommit); err != nil {
				return nil, err
			}
		}
		out.LastGood = version(good)
	}
	if state.TemplateName != "" {
		out.Template = &linkv1.AgentTemplate{Name: state.TemplateName, Version: live.TemplateVersion, Latest: latest(state), Commits: state.Templates}
	}
	return out, nil
}

func version(v *directory.Version) *linkv1.Version {
	return &linkv1.Version{Commit: v.CommitID, Message: v.Message, Definition: v.Definition}
}
