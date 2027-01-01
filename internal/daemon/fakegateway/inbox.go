// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway

import (
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type inbox struct {
	limits   *linkv1.RunLimits
	reports  []*linkv1.ReportInboxEntriesRequest
	finished []*linkv1.FinishInboxRunRequest
	reruns   []*linkv1.InboxEvent
	sends    []*linkv1.SendToSessionRequest
	asked    []*linkv1.RerunInboxRequest
	refusal  string
}

func (g *Gateway) SetRunLimits(l *linkv1.RunLimits) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inbox.limits = l
}

func (g *Gateway) SendInboxEvent(ev *linkv1.InboxEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sendInboxEventLocked(ev)
}

func (g *Gateway) sendInboxEventLocked(ev *linkv1.InboxEvent) {
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_InboxEvent{InboxEvent: ev}})
}

func (g *Gateway) SendInboxState(st *linkv1.InboxState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_InboxState{InboxState: st}})
}

func (g *Gateway) RerunNext(evs ...*linkv1.InboxEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inbox.reruns = evs
}

func (g *Gateway) RefuseTools(why string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inbox.refusal = why
}

func (g *Gateway) SessionSends() []*linkv1.SendToSessionRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.inbox.sends)
}

func (g *Gateway) InboxReruns() []*linkv1.RerunInboxRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.inbox.asked)
}

func (g *Gateway) rerunLocked() []*linkv1.InboxRunRef {
	var refs []*linkv1.InboxRunRef
	for _, ev := range g.inbox.reruns {
		ev.Commit = g.agentLive.GetLive().GetCommit()
		g.sendInboxEventLocked(ev)
		refs = append(refs, ev.GetRef())
	}
	g.inbox.reruns = nil
	return refs
}

func (g *Gateway) FinishedRuns() []*linkv1.FinishInboxRunRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.inbox.finished)
}

func (g *Gateway) EntryReports() []*linkv1.ReportInboxEntriesRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.inbox.reports)
}

func (s *server) ReportInboxEntries(_ context.Context, r *linkv1.ReportInboxEntriesRequest) (*linkv1.ReportInboxEntriesResponse, error) {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	s.g.inbox.reports = append(s.g.inbox.reports, r)
	s.g.notify()
	return &linkv1.ReportInboxEntriesResponse{}, nil
}

func (s *server) FinishInboxRun(_ context.Context, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	s.g.inbox.finished = append(s.g.inbox.finished, r)
	s.g.notify()
	resp := &linkv1.FinishInboxRunResponse{}
	for _, m := range r.GetMessages() {
		resp.Deliveries = append(resp.Deliveries, &linkv1.InboxDelivery{SessionId: "ses_" + m.GetSession()})
	}
	return resp, nil
}

func (s *server) SendToSession(_ context.Context, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error) {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	s.g.inbox.sends = append(s.g.inbox.sends, r)
	s.g.notify()
	switch {
	case s.g.down:
		return nil, status.Error(codes.Unavailable, "fakegateway: down")
	case s.g.inbox.refusal != "":
		return &linkv1.SendToSessionResponse{Error: s.g.inbox.refusal}, nil
	}
	return &linkv1.SendToSessionResponse{SessionId: "ses_" + strings.TrimPrefix(r.GetTarget(), "ses_")}, nil
}

func (s *server) RerunInbox(_ context.Context, r *linkv1.RerunInboxRequest) (*linkv1.RerunInboxResponse, error) {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	s.g.inbox.asked = append(s.g.inbox.asked, r)
	s.g.notify()
	switch {
	case s.g.down:
		return nil, status.Error(codes.Unavailable, "fakegateway: down")
	case s.g.inbox.refusal != "":
		return &linkv1.RerunInboxResponse{Error: s.g.inbox.refusal}, nil
	}
	return &linkv1.RerunInboxResponse{Reruns: s.g.rerunLocked()}, nil
}
