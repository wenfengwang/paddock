// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

// Instance is a sandbox provider as somebody configured it.
type Instance struct{ Kind, Config string }

// Opened is an instance's provider as it was configured when it was opened. Whoever opens it closes it.
type Opened struct {
	sandbox.Provider
	Kind      string
	BaseImage string
	IdleSleep time.Duration
}

const projectInstancePrefix = "sbp_"

func projectInstance(id string) bool { return strings.HasPrefix(id, projectInstancePrefix) }

func scope(id string) string {
	if projectInstance(id) {
		return "project"
	}
	return "deployment"
}

var errInstanceGone = errors.New("the sandbox provider is gone")

// instance is an instance as it is configured now. One of another kind than the sandbox was made by does not know it.
func (s *Service) instance(ctx context.Context, id, kind string) (Instance, error) {
	in, ok := s.opts.Deployment[id]
	var err error
	if projectInstance(id) {
		var res *svcv1.GetSandboxProviderResponse
		res, err = s.opts.Api.GetSandboxProvider(ctx, &svcv1.GetSandboxProviderRequest{Id: id})
		in, ok = Instance{Kind: res.GetKind(), Config: res.GetConfig()}, status.Code(err) != codes.NotFound
	}
	switch {
	case !ok && err == nil:
		err = fmt.Errorf("%w: sandbox.providers lists no instance %q", errInstanceGone, id)
	case !ok:
		err = fmt.Errorf("%w: %w", errInstanceGone, err)
	case err == nil && kind != "" && in.Kind != kind:
		err = fmt.Errorf("%w: it has kind %s, not the record's %s", errInstanceGone, in.Kind, kind)
	}
	if err != nil {
		return in, fmt.Errorf("lifecycle: sandbox provider %s: %w", id, err)
	}
	return in, nil
}

func (s *Service) openInstance(ctx context.Context, id, kind string) (Opened, error) {
	in, err := s.instance(ctx, id, kind)
	if err != nil {
		return Opened{}, err
	}
	o, err := s.opts.Open(in.Kind, in.Config)
	if err != nil {
		return o, fmt.Errorf("lifecycle: sandbox provider %s: %w", id, err)
	}
	return o, nil
}

type providersKey struct{}

type providers struct {
	mu   sync.Mutex
	open map[string]Opened
}

// withProviders keeps each provider that an operation opens until the operation ends.
func withProviders(ctx context.Context) (context.Context, func()) {
	p := &providers{open: map[string]Opened{}}
	return context.WithValue(ctx, providersKey{}, p), func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, o := range p.open {
			o.Close()
		}
	}
}

func (s *Service) provider(ctx context.Context, r *Record) (Opened, error) {
	p := ctx.Value(providersKey{}).(*providers)
	p.mu.Lock()
	defer p.mu.Unlock()
	if o, ok := p.open[r.Provider]; ok {
		return o, nil
	}
	o, err := s.openInstance(ctx, r.Provider, r.Kind)
	if err == nil {
		p.open[r.Provider] = o
	}
	return o, err
}

// CheckInstances refuses a start without an instance of the deployment that holds a sandbox, and tries the deletes again
// that wait for a changed deployment, once the process with the old one has let go of them.
func (s *Service) CheckInstances(ctx context.Context) error {
	recs, err := s.readable(ctx, `WHERE record ? 'provider' AND NOT starts_with(record ->> 'provider', $1)`,
		projectInstancePrefix)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if _, err := s.instance(ctx, r.Provider, r.Kind); err != nil && r.SandboxID != "" && !r.Deleted {
			return fmt.Errorf("a record with a sandbox: %w", err)
		}
	}
	for _, r := range recs {
		if !r.Deleted {
			continue
		}
		s.wg.Go(func() {
			err := s.await(s.ctx, r.AgentID, s.idle)
			if err == nil {
				err = s.retryDeletes(s.ctx, `record ? 'blocked' AND agent_id = $1`, r.AgentID)
			}
			if err != nil && s.ctx.Err() == nil {
				s.log.Error("lifecycle: retry deployment cleanup at startup", "agent_id", r.AgentID, "alert", true, "error", err)
			}
		})
	}
	return nil
}
