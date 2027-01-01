// SPDX-License-Identifier: AGPL-3.0-only

package sandboxfake

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

type Provider struct {
	sandbox.Provider

	mu         sync.Mutex
	runEnd     time.Time
	inject     map[string]bool
	creates    []sandbox.CreateRequest
	sets       []sandbox.Secrets
	failCreate error
	rebootGate <-chan struct{}
	killGate   <-chan struct{}
	reboots    map[string]int
	killErr    error
	resumeErr  error
	resumeGate chan struct{}
	pauseErr   error
	running    map[string]bool
}

func (p *Provider) FailResume(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumeErr = err
}

func (p *Provider) HoldResume() (release func()) {
	gate := make(chan struct{})
	p.mu.Lock()
	p.resumeGate = gate
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.resumeGate = nil
		p.mu.Unlock()
		close(gate)
	}
}

func (p *Provider) FailPause(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pauseErr = err
}

func (p *Provider) Running(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running[id]
}

func (p *Provider) setRunning(id string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running = map[string]bool{}
	}
	p.running[id] = on
}

func (p *Provider) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	p.mu.Lock()
	gate := p.resumeGate
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return sandbox.Resumed{}, ctx.Err()
		}
	}
	res, err := p.Provider.Resume(ctx, id)
	if err != nil {
		return res, err
	}
	p.setRunning(id, true)
	p.mu.Lock()
	fail := p.resumeErr
	p.mu.Unlock()
	return res, fail
}

func (p *Provider) Pause(ctx context.Context, id string) error {
	p.mu.Lock()
	fail := p.pauseErr
	p.mu.Unlock()
	if fail != nil {
		return fail
	}
	if err := p.Provider.Pause(ctx, id); err != nil {
		return err
	}
	p.setRunning(id, false)
	return nil
}

func (p *Provider) Creates() []sandbox.CreateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sandbox.CreateRequest(nil), p.creates...)
}

func (p *Provider) FailNextCreate() {
	p.FailNextCreateWith(errors.New("sandboxfake: the connection broke after the create"))
}

func (p *Provider) FailNextCreateWith(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failCreate = err
}

func (p *Provider) BlockReboot(gate <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rebootGate = gate
}

func (p *Provider) Reboots(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reboots[id]
}

func (p *Provider) Reboot(ctx context.Context, id string) error {
	p.mu.Lock()
	if p.reboots == nil {
		p.reboots = map[string]int{}
	}
	p.reboots[id]++
	gate := p.rebootGate
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return p.Provider.Reboot(ctx, id)
}

func (p *Provider) FailKill(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killErr = err
}

func (p *Provider) BlockKill(gate <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killGate = gate
}

func (p *Provider) Kill(ctx context.Context, id string) error {
	p.mu.Lock()
	fail, gate := p.killErr, p.killGate
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail != nil {
		return fail
	}
	return p.Provider.Kill(ctx, id)
}

func (p *Provider) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	p.mu.Lock()
	p.creates = append(p.creates, req)
	fail := p.failCreate
	p.failCreate = nil
	p.mu.Unlock()
	id, err := p.Provider.Create(ctx, req)
	if err == nil {
		p.setRunning(id, true)
	}
	if err == nil && fail != nil {
		return "", fail
	}
	return id, err
}

func Wrap(p sandbox.Provider) *Provider { return &Provider{Provider: p} }

func (p *Provider) SetRunEnd(end time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runEnd = end
}

func (p *Provider) InjectFor(hosts ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inject = map[string]bool{}
	for _, h := range hosts {
		p.inject[h] = true
	}
}

func (p *Provider) Sets() []sandbox.Secrets {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sandbox.Secrets(nil), p.sets...)
}

func (p *Provider) KeepAlive(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := p.Provider.KeepAlive(ctx, id)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.runEnd.IsZero() && sb.State == sandbox.StateRunning {
		sb.RunEnd = p.runEnd
	}
	return sb, err
}

func (p *Provider) Inject(ctx context.Context, id string, s sandbox.Secrets) (sandbox.Secrets, error) {
	p.mu.Lock()
	p.sets = append(p.sets, s)
	inject := p.inject
	p.mu.Unlock()
	if inject == nil {
		return p.Provider.Inject(ctx, id, s)
	}
	marked := sandbox.Secrets{}
	for _, c := range s.Credentials {
		c.Injected = inject[c.Host]
		marked.Credentials = append(marked.Credentials, c)
	}
	for _, b := range s.Bound {
		headers := make([]sandbox.BoundHeader, 0, len(b.Headers))
		for _, h := range b.Headers {
			h.Injected = inject[h.Host]
			headers = append(headers, h)
		}
		b.Headers = headers
		marked.Bound = append(marked.Bound, b)
	}
	return marked, nil
}
