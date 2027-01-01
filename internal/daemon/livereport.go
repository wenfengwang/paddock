// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/corejson"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const liveTimeout = 10 * time.Second

// reportLive tells the gateway what the session's harness runs with, and what it says of its threads and tasks.
func (d *Daemon) reportLive(s *session) {
	h := s.h
	if h == nil {
		return
	}
	if h.reportAgain = h.reporting || h.changing; h.reportAgain {
		return
	}
	h.reporting = true
	asOf := s.stored
	d.bg.Go(func() {
		ctx, cancel := context.WithTimeout(d.ctx, liveTimeout)
		defer cancel()
		facts, err := h.Facts(ctx)
		work, _ := h.Work(ctx)
		facts = proto.CloneOf(facts)
		d.post(func() { d.reportedLive(s, h, facts, work, asOf, err) })
	})
}

func (d *Daemon) reportedLive(s *session, h *harness, facts *corev1.LiveFacts, work *corev1.LiveWork, asOf *string, err error) {
	h.reporting, h.ended = false, h.ended || errors.Is(err, adapter.ErrEnded)
	if s.h != h || s.deleted() {
		return
	}
	if h.reportAgain {
		d.reportLive(s)
		return
	}
	report := &linkv1.LiveReport{SessionId: s.id}
	if work != nil {
		d.saysOfWork(s, h, work, asOf)
		report.Work, report.AsOf = h.work, h.workAsOf
	}
	if proto.Size(facts) > 0 {
		report.Facts, report.CheckedAt = d.runsWith(s, h, facts), corejson.FormatTime(d.now())
	}
	if report.Work != nil || report.Facts != nil {
		d.sendLive(report)
	}
}

func (d *Daemon) sendLive(r *linkv1.LiveReport) {
	d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_LiveReport{LiveReport: r}})
}

// saysOfWork keeps what a harness says of its threads and tasks, and says whether that is new. An error in it can name
// a secret.
func (d *Daemon) saysOfWork(s *session, h *harness, work *corev1.LiveWork, asOf *string) (news bool) {
	work = proto.CloneOf(work)
	for _, t := range work.GetThreads() {
		if t.Error != nil {
			t.Error = proto.String(d.redact(s, *t.Error))
		}
	}
	news = asOf != h.workAsOf || !proto.Equal(work, h.work)
	h.work, h.workAsOf = work, asOf
	return news
}

// runsWith adds what a harness said to what it had said before, because it leaves out what it could not read.
func (d *Daemon) runsWith(s *session, h *harness, facts *corev1.LiveFacts) *corev1.LiveFacts {
	s.mask.servers(d.env.Values(), facts.GetMcpServers().GetValues())
	d.hideSecrets(facts.GetEnv())
	for _, m := range facts.GetMcpServers().GetValues() {
		d.serverSeen(s, serverStatus{Name: m.GetName(), State: m.GetState(), Error: m.Error})
	}
	if h.facts == nil {
		h.facts = &corev1.LiveFacts{}
	}
	facts.ProtoReflect().Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		h.facts.ProtoReflect().Set(f, v)
		return true
	})
	told := proto.CloneOf(h.facts)
	for _, name := range []**string{&told.Model, &told.SmallModel, &told.Effort, &told.PermissionMode} {
		if deref(*name) == "" {
			*name = nil
		}
	}
	return told
}

func (d *Daemon) reportAllLive() {
	for _, s := range d.sessions {
		d.reportLive(s)
	}
}

func (d *Daemon) hideSecrets(env *corev1.NullableStringMap) {
	secrets := d.hiddenNames()
	for k, v := range env.GetValues() {
		if secrets[k] {
			v.Value = nil
		}
	}
}
