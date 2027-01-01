// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func identify(keys signedtoken.Verifier, now func() time.Time) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		c, err := signedtoken.VerifyIncoming(ctx, keys, signedtoken.AudienceGateway, now())
		if err != nil {
			return "", err
		}
		return c.Subject, nil
	}
}

func sandbox(api svcv1.ApiClient,
	runtime svcv1.RuntimeClient) func(ctx context.Context, agentID string) (link.Sandbox, error) {
	return func(ctx context.Context, agentID string) (link.Sandbox, error) {
		r, err := api.GetModelEndpoint(ctx, &svcv1.GetModelEndpointRequest{AgentId: agentID})
		if err != nil {
			return link.Sandbox{}, err
		}
		w, err := runtime.GetSandboxWelcome(ctx, &svcv1.GetSandboxWelcomeRequest{AgentId: agentID})
		if err != nil {
			return link.Sandbox{}, err
		}
		eps := r.GetModelEndpoints()
		for _, e := range eps {
			e.BaseUrl = w.GetModelBaseUrl()
		}
		return link.Sandbox{ModelEndpoints: eps, ModelBaseURL: w.GetModelBaseUrl(), Resumes: w.GetResumes()}, nil
	}
}

func modelEndpoints(api svcv1.ApiClient) func(ctx context.Context, agentID string) (map[string]*linkv1.ModelEndpoint, error) {
	return func(ctx context.Context, agentID string) (map[string]*linkv1.ModelEndpoint, error) {
		r, err := api.GetModelEndpoint(ctx, &svcv1.GetModelEndpointRequest{AgentId: agentID})
		if err != nil {
			return nil, err
		}
		return r.GetModelEndpoints(), nil
	}
}

func agentUsage(api svcv1.ApiClient) func(ctx context.Context, agentID string) (*linkv1.AgentUsage, error) {
	return func(ctx context.Context, agentID string) (*linkv1.AgentUsage, error) {
		return api.GetAgentUsage(ctx, &svcv1.GetAgentUsageRequest{AgentId: agentID})
	}
}
