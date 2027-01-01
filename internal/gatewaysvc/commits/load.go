// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	loadLimit = 90 * time.Second
	loadPoll  = 500 * time.Millisecond
	wakeAgain = 10 * time.Second
)

type loader func(ctx context.Context, r *directory.Repo, commit string, entries map[string]string,
	files []string) (*linkv1.LoadedEntries, error)

func (s *Service) load(agentID string) loader {
	deadline := time.Now().Add(s.loadLimit)
	return func(ctx context.Context, r *directory.Repo, commit string, entries map[string]string,
		files []string) (*linkv1.LoadedEntries, error) {
		needed, err := s.opts.Inbox.NeedsLoading(ctx, s.opts.Pool, agentID, entries, files)
		if err != nil || !needed {
			return nil, err
		}
		pack, err := r.Pack(ctx, commit)
		if err != nil {
			return nil, err
		}
		check := &linkv1.CheckCommit{Commit: commit}
		if pack != nil {
			check.Pack = pack.Data
		}
		within, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		loaded, err := s.loadInSandbox(within, agentID, check, deadline)
		if within.Err() != nil && ctx.Err() == nil && loaded == nil {
			return nil, apierror.Unavailable("sandbox",
				"the agent's sandbox did not load the function in time. Nothing changed; try again")
		}
		return loaded, err
	}
}

func (s *Service) loadInSandbox(ctx context.Context, agentID string, check *linkv1.CheckCommit,
	deadline time.Time) (*linkv1.LoadedEntries, error) {
	poll := time.NewTicker(loadPoll)
	defer poll.Stop()
	for woken := (time.Time{}); ; {
		a, err := projection.ReadAgent(ctx, s.opts.Pool, agentID)
		if err != nil {
			return nil, err
		}
		if a != nil && a.LostEvent != "" {
			return nil, apierror.Conflict("sandbox_lost",
				"a function has to be loaded, and the agent's sandbox is lost")
		}
		reply, err := s.opts.Link.CheckCommit(ctx, agentID, check, deadline)
		if err != nil {
			return nil, err
		}
		if e := reply.GetError(); e != nil {
			return nil, apierror.Unavailable("sandbox",
				"the agent's sandbox could not check the commit: %s. Nothing changed; try again", e.GetMessage())
		}
		if l := reply.GetResult().GetLoadedEntries(); l != nil {
			return l, nil
		}
		if time.Since(woken) > wakeAgain {
			woken = time.Now()
			s.opts.Lifecycle.Wake(ctx, agentID, "commit", "")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-poll.C:
		}
	}
}
