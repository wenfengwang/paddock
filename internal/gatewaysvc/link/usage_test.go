// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type usage struct {
	mu   sync.Mutex
	used *linkv1.AgentUsage
	err  error
	asks int
}

func (u *usage) set(today, month int64, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.used, u.err = &linkv1.AgentUsage{Today: &corev1.Usage{InputTokens: today}, Month: &corev1.Usage{InputTokens: month}}, err
}

func (u *usage) read(context.Context, string) (*linkv1.AgentUsage, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asks++
	return proto.CloneOf(u.used), u.err
}

func (u *usage) asked(t *testing.T, more int) {
	t.Helper()
	u.mu.Lock()
	want := u.asks + more
	u.mu.Unlock()
	for deadline := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		u.mu.Lock()
		done := u.asks >= want
		u.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the usage was not asked for again")
		}
	}
}

func TestADaemonIsToldWhatItsAgentUsed(t *testing.T) {
	e := newEnv(t)
	u := &usage{}
	u.set(3, 40, nil)
	e.gatewayWith("gw", func(o *link.Options) { o.Usage, o.UsageInterval = u.read, 10*time.Millisecond })
	isUsage := func(f *linkv1.GatewayFrame) bool { return f.GetAgentUsage() != nil }
	next := func(d *daemon, today, month int64) {
		t.Helper()
		if got := d.next(isUsage).GetAgentUsage(); got.GetToday().GetInputTokens() != today || got.GetMonth().GetInputTokens() != month {
			t.Fatalf("the daemon was told %v, want %d today and %d this month", got, today, month)
		}
	}

	d, _ := e.connect("gw", hello(e.agent, "dmn_1", linkv1.Start_START_FIRST_BOOT))
	next(d, 3, 40)
	u.asked(t, 3)
	d.none(isUsage)

	u.set(0, 0, errors.New("the api is away"))
	u.asked(t, 3)
	d.none(isUsage)

	u.set(5, 42, nil)
	next(d, 5, 42)

	again, _ := e.connect("gw", hello(e.agent, "dmn_2", linkv1.Start_START_RESTART))
	next(again, 5, 42)
}
