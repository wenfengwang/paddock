// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (d *Daemon) noticeSandboxChange(s *session) {
	sc := s.state.GetSandboxChange()
	if sc == nil || sc.GetNoticed() || s.noticed == sc.GetEventId() {
		return
	}
	cause := sc.GetEventId()
	s.noticed = cause
	d.queueNotice(s, sc.GetReason(), noticeText(sc.GetReason()), &cause, nil)
}

func (d *Daemon) queueNotice(s *session, reason, text string, cause *string, cont *continuation) {
	e, h := d.noticeEvent(s, reason, text, cause, cont)
	d.store(e)
	d.hold(s, h)
}

func (d *Daemon) noticeEvent(s *session, reason, text string, cause *string, cont *continuation) (*linkv1.Event, *held) {
	m := &corev1.Message{Id: ids.New("msg"), Kind: string(types.KindSystem),
		Content:  &corev1.Message_System{System: &corev1.SystemContent{Text: text, Reason: reason}},
		Metadata: &structpb.Struct{}}
	e := d.event(s, nil, nil, systemActor, cause, &corev1.MessageQueuedData{Message: m})
	return e, &held{q: &linkv1.Queued{EventId: e.GetId(), Actor: systemActor, Message: m}, cont: cont}
}

var causeWords = map[string]string{
	"daemon_restart": "a daemon restart. The restart succeeded",
	"daemon_crash":   "a daemon crash. The daemon is running again",
	"daemon_update":  "a daemon update. The update succeeded",
	"daemon_hung":    "a sandbox reboot after the daemon stopped responding. The sandbox is running again",
	"cold_boot":      "a cold boot of the sandbox. The sandbox is running again",
}

// interruptedText quotes what the turn took since the agent last said or did something in it: a harness says that it has
// taken a message before it has written it down. What an agent did while its daemon hung is in no log.
func (d *Daemon) interruptedText(t *openTurn, reason string, gone []string) string {
	var b strings.Builder
	at := ""
	if start, err := corejson.ParseTime(t.startedAt); err == nil {
		at = " (started at " + start.UTC().Format("15:04") + " UTC)"
	}
	words, ok := causeWords[reason]
	if !ok {
		words = "an event of the sandbox (" + reason + ")"
	}
	var given []string
	for _, q := range t.taken {
		if text := d.textOf(q.GetMessage()); text != "" {
			given = append(given, text)
		}
	}
	when, untouched := "", len(given) > 0 && !t.signed && reason != "daemon_hung"
	if untouched {
		when = " before you had answered,"
	}
	fmt.Fprintf(&b, "Your previous turn%s was interrupted%s by %s.", at, when, words)
	switch len(gone) {
	case 0:
	case 1:
		fmt.Fprintf(&b, " %s is no longer running.", capitalize(gone[0]))
	default:
		fmt.Fprintf(&b, " %s and %s are no longer running.", capitalize(strings.Join(gone[:len(gone)-1], ", ")), gone[len(gone)-1])
	}
	if !untouched || len(gone) > 0 {
		b.WriteString(" Check the current state before you continue.")
	}
	if len(given) > 0 {
		quote := strings.Join(given, "\n\n")
		if len(quote) > resultLimit {
			quote = cut(structpb.NewStringValue(quote), resultLimit).GetStringValue()
		}
		b.WriteString(" This is what you were given last, in case it is missing above:\n\n" + quote)
	}
	return b.String()
}

func goneAtExit(s *session) []string {
	var gone []string
	for _, x := range s.beside() {
		if x.task || x.background {
			gone = append(gone, "background "+x.word()+" "+x.id)
		}
	}
	return gone
}

func noticeText(reason string) string {
	switch reason {
	case "rolled_back":
		return "Your sandbox woke from an older snapshot before this turn. What happened between that snapshot and the wake is gone: file changes, and any turns this conversation had in that time, which the user may still see. Check the current state before you continue."
	case "recreated":
		return "Your sandbox was recreated before this turn. The new one started with an empty workspace, and the earlier conversation history is gone."
	case "conversation_lost":
		return "The earlier conversation history of this session could not be restored and is gone. This is a new conversation."
	}
	return "Your session was affected by " + reason + "."
}

func threadWord(kind string) string {
	switch types.ThreadKind(kind) {
	case types.ThreadWorkflow:
		return "workflow"
	case types.ThreadWorkflowAgent:
		return "workflow agent"
	}
	return "subagent"
}

func taskWord(kind string) string {
	switch types.TaskKind(kind) {
	case types.TaskShell:
		return "shell"
	case types.TaskMonitor:
		return "monitor"
	}
	return "task"
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
