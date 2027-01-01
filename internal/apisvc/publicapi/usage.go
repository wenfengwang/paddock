// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Service) GetSessionUsage(ctx context.Context, in *publicv1.GetSessionUsageRequest) (*publicv1.UsageRows, error) {
	return s.usage(ctx, in, usage.Query{Agents: []string{route.Of(ctx).Agent}, Session: in.GetSessionId()})
}

func (s *Service) GetAgentUsage(ctx context.Context, in *publicv1.GetAgentUsageRequest) (*publicv1.UsageRows, error) {
	return s.usage(ctx, in, usage.Query{Agents: []string{in.GetAgentId()}})
}

func (s *Service) GetProjectUsage(ctx context.Context, in *publicv1.GetProjectUsageRequest) (*publicv1.UsageRows, error) {
	for _, id := range in.GetAgent() {
		a, err := registry.Get(ctx, s.DB, id, registry.Plain)
		if err != nil {
			return nil, err
		}
		if a == nil || a.ProjectID != in.GetProjectId() {
			return nil, apierror.Invalid("agent", "the project has no agent %s", id)
		}
	}
	return s.usage(ctx, in, usage.Query{Project: in.GetProjectId(), Agents: in.GetAgent()})
}

func (s *Service) usage(ctx context.Context, in interface {
	GetFrom() string
	GetTo() string
	GetBucket() string
	GetGroup() []string
}, q usage.Query) (*publicv1.UsageRows, error) {
	q.Bucket, q.Group = in.GetBucket(), in.GetGroup()
	var err error
	at := func(field, v string) *time.Time {
		if v == "" || err != nil {
			return nil
		}
		t, perr := time.Parse(time.RFC3339Nano, v)
		if perr != nil {
			err = apierror.Invalid(field, "%s is an RFC 3339 time", field)
		}
		return &t
	}
	q.From, q.To = at("from", in.GetFrom()), at("to", in.GetTo())
	if err == nil && q.From != nil && q.To != nil && q.From.After(*q.To) {
		err = apierror.Invalid("from", "from is after to")
	}
	if err != nil {
		return nil, err
	}
	rows, err := usage.Read(ctx, s.DB, q)
	return &publicv1.UsageRows{Rows: rows}, err
}
