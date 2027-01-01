// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"errors"
	"fmt"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

func (s *Service) Find(ctx context.Context, agentID, field, name string) (*directory.Version, error) {
	v, err := directory.Find(ctx, s.opts.Pool, agentID, name)
	switch {
	case errors.Is(err, directory.ErrNotFound):
		return nil, apierror.NotFound("no commit %s was ever live", name)
	case errors.Is(err, directory.ErrAmbiguous):
		return nil, apierror.Invalid(field, "more than one commit starts with %s: give more of its id", name)
	}
	return v, err
}

func (s *Service) List(ctx context.Context, agentID string, before int64, limit int) ([]*directory.Version, error) {
	return directory.List(ctx, s.opts.Pool, agentID, before, limit)
}

func (s *Service) Diff(ctx context.Context, agentID string,
	v *directory.Version) (diff string, truncated bool, err error) {
	err = s.opts.Directory.Do(ctx, agentID, func(r *directory.Repo) error {
		diff, truncated, err = r.Diff(ctx, v.Previous, v.CommitID)
		return err
	})
	return diff, truncated, err
}

func (s *Service) ReadLive(ctx context.Context, agentID string, read func(agentdir.Tree) error) error {
	return s.opts.Directory.Do(ctx, agentID, func(r *directory.Repo) error {
		if r.State.LiveCommit == "" {
			return fmt.Errorf("%w: agent %s", control.ErrNotFound, agentID)
		}
		t, err := r.Tree(ctx, r.State.LiveCommit)
		if err != nil {
			return err
		}
		return read(t)
	})
}
