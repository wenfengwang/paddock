// SPDX-License-Identifier: AGPL-3.0-only

package linkcut

import (
	"slices"
	"strconv"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// Place is a step of an agent's commit or event, of a version's trial or of an update of paddockd, and how one knows
// that the agent is there: one of the fields after Name says it.
type Place struct {
	Name string
	// Held picks the message that is on its way there, for Hold or Lose.
	Held func(proto.Message) bool
	// Waits is the part of the entry's function that waits there, with the code of Wait.
	Waits Part
	// File is in the sandbox once the step is reached. paddockd takes it within 100 milliseconds, so stop
	// paddockd (SIGSTOP) before.
	File string
	// Asleep: the sandbox sleeps before the event comes.
	Asleep bool
}

type Part string

const (
	Module  Part = "module"  // its top level, which runs when paddockd loads it
	Handler Part = "handler" // its default export, which runs for an event
)

// Commit is the way of a commit, by the diagram of design/spec/351 section 3.1.
var Commit = []Place{
	{Name: "the hook has pushed, and paddockd has not taken it", File: "/home/user/.paddock/.git/paddock/*.json"},
	{Name: "the functions load", Waits: Module},
	{Name: "the push is on its way", Held: is[*linkv1.PushCommitRequest]},
	{Name: "the gateway has stored the commit, and its answer is on the way", Held: is[*linkv1.PushCommitResponse]},
	{Name: "AgentLive is on its way", Held: agentLive},
	{Name: "the packs are on their way", Held: is[*linkv1.PackPart]},
	{Name: "paddockd has switched, and has not reported it", Held: appends("session.config.applied")},
}

// Event is the way of an event and its message, by the diagram of design/spec/351 section 6.1.
var Event = []Place{
	{Name: "the event is stored, and the sandbox wakes", Asleep: true, Held: fromDaemon(func(f *linkv1.DaemonFrame) bool { return f.GetHello() != nil })},
	{Name: "the event is on its way", Held: fromGateway(func(f *linkv1.GatewayFrame) bool { return f.GetInboxEvent() != nil })},
	{Name: "the function runs", Waits: Handler},
	{Name: "the record is written, and the result is on its way", Held: is[*linkv1.FinishInboxRunRequest]},
	{Name: "the gateway has applied the result, and its answer is on the way", Held: is[*linkv1.FinishInboxRunResponse]},
	{Name: "the message is on its way to the session", Held: queued(func(*corev1.Message) bool { return true })},
	{Name: "paddockd has taken the message, and that is not stored", Held: appends("message.accepted")},
}

// Trial is the way of a version that does not start, by the diagram of design/spec/351 section 9.
var Trial = []Place{
	{Name: "the first attempt has failed, and that is not stored", Held: attempt(1)},
	{Name: "the last attempt has failed, and that is not stored", Held: attempt(4)},
	{Name: "the report is on its way", Held: is[*linkv1.ReportVersionRequest]},
	{Name: "the gateway has rolled back, and its answer is on the way", Held: is[*linkv1.ReportVersionResponse]},
	{Name: "the rollback is on its way", Held: fromGateway(func(f *linkv1.GatewayFrame) bool {
		return strings.HasPrefix(f.GetAgentLive().GetLive().GetMessage(), "Roll back to ")
	})},
	{Name: "the notice is on its way to the session", Held: queued(func(m *corev1.Message) bool { return m.GetSystem().GetReason() == "version_start_failed" })},
}

// Proof is what follows the first word of a version that starts.
var Proof = []Place{
	{Name: "the proof is on its way", Held: is[*linkv1.ReportVersionRequest]},
	{Name: "the gateway has stored the proof, and its answer is on the way", Held: is[*linkv1.ReportVersionResponse]},
}

// Update is the way of paddockd to its next release, by design/spec/262 section 6.10.
var Update = []Place{
	{Name: "the word to move is on its way", Held: fromGateway(func(f *linkv1.GatewayFrame) bool { return f.GetUpdate() != nil })},
	{Name: "the next paddockd says Hello", Held: fromDaemon(func(f *linkv1.DaemonFrame) bool { return f.GetHello().GetStart() == linkv1.Start_START_UPDATE })},
}

var agentLive = fromGateway(func(f *linkv1.GatewayFrame) bool { return f.GetAgentLive() != nil })

func is[M proto.Message](m proto.Message) bool {
	_, ok := m.(M)
	return ok
}

func fromGateway(what func(*linkv1.GatewayFrame) bool) func(proto.Message) bool {
	return func(m proto.Message) bool {
		f, ok := m.(*linkv1.GatewayFrame)
		return ok && what(f)
	}
}

func queued(what func(*corev1.Message) bool) func(proto.Message) bool {
	return fromGateway(func(f *linkv1.GatewayFrame) bool {
		return slices.ContainsFunc(f.GetSessionChanged().GetSession().GetQueued(), func(q *linkv1.Queued) bool { return what(q.GetMessage()) })
	})
}

func fromDaemon(what func(*linkv1.DaemonFrame) bool) func(proto.Message) bool {
	return func(m proto.Message) bool {
		f, ok := m.(*linkv1.DaemonFrame)
		return ok && what(f)
	}
}

func appends(event string) func(proto.Message) bool {
	return appended(func(e *linkv1.Event) bool { return e.GetType() == event })
}

func attempt(n int64) func(proto.Message) bool {
	return appended(func(e *linkv1.Event) bool { return e.GetData().GetAgentCommitStartFailed().GetAttempt() == n })
}

func appended(what func(*linkv1.Event) bool) func(proto.Message) bool {
	return fromDaemon(func(f *linkv1.DaemonFrame) bool { return slices.ContainsFunc(f.GetAppend().GetEvents(), what) })
}

// Wait is a line of a function: it writes the file here, and waits until the file on is there. Paths are
// absolute. Loading has 10 seconds, a run has 60.
func Wait(here, on string) string {
	return "{ const fs = await import(\"node:fs\"); if (!fs.existsSync(" + strconv.Quote(on) + ")) { fs.writeFileSync(" + strconv.Quote(here) +
		", \"\"); while (!fs.existsSync(" + strconv.Quote(on) + ")) await new Promise((r) => setTimeout(r, 20)); } }"
}
