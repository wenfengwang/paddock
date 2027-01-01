// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	viewv1 "github.com/wenfengwang/paddock/internal/proto/paddock/view/v1"
)

// forkKeptIDs are the ids that a copy keeps, by the field's name where that says what it names.
var (
	forkKeptNames = []string{"agent_id", "thread_id", "parent_thread_id", "spawned_thread_id", "continued_thread_id", "turn_id", "open_turn_id", "task_id", "message_id", "model_message_id", "call_id",
		"external_id", "harness_session_id", "harness_turn_id"}
	forkKeptIDs = map[protoreflect.FullName]bool{
		"paddock.core.v1.Actor.id":                         true,
		"paddock.core.v1.Message.id":                       true,
		"paddock.core.v1.Question.id":                      true,
		"paddock.core.v1.QuestionOption.id":                true,
		"paddock.core.v1.QuestionAnswer.option_ids":        true,
		"paddock.core.v1.SessionTurnStartedData.continues": true,
		"paddock.core.v1.Trigger.id":                       true,
		"paddock.link.v1.MainTurn.continues":               true,
		"paddock.public.v1.Item.id":                        true,
		"paddock.public.v1.SessionLastTurn.id":             true,
		"paddock.public.v1.Task.id":                        true,
		"paddock.public.v1.Thread.id":                      true,
		"paddock.public.v1.Turn.id":                        true,
	}
	// notStored are the fields that a row has only once it was read.
	notStored = map[protoreflect.FullName]bool{
		"paddock.link.v1.SessionState.session_id":            true,
		"paddock.link.v1.SessionState.queued":                true,
		"paddock.link.v1.SessionState.answers":               true,
		"paddock.link.v1.MainTurn.taken":                     true,
		"paddock.public.v1.SessionSummary.pending_questions": true,
		"paddock.public.v1.Turn.items":                       true,
		"paddock.public.v1.Turn.results":                     true,
	}
)

func idLike(fd protoreflect.FieldDescriptor) bool {
	name := string(fd.Name())
	for _, suffix := range []string{"_id", "_ids", "event", "cause"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return slices.Contains([]string{"id", "continues", "via", "spawned_by", "reply_to"}, name)
}

func TestForkIDFieldsCoverEveryEventData(t *testing.T) {
	used, seen := map[protoreflect.FullName]bool{}, map[protoreflect.FullName]bool{}
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if strings.HasPrefix(string(md.FullName()), "google.protobuf.") || seen[md.FullName()] {
			return
		}
		seen[md.FullName()] = true
		for i := range md.Fields().Len() {
			fd := md.Fields().Get(i)
			value := fd
			if fd.IsMap() {
				value = fd.MapValue()
			}
			switch {
			case notStored[fd.FullName()]:
			case value.Message() != nil:
				walk(value.Message())
			case renamed[fd.FullName()]:
				used[fd.FullName()] = value.Kind() == protoreflect.StringKind && !fd.IsMap()
			case value.Kind() == protoreflect.StringKind && idLike(fd) && !slices.Contains(forkKeptNames, string(fd.Name())) && !forkKeptIDs[fd.FullName()]:
				t.Errorf("%s may hold an event or session id; rename it in a copy (renamed) or keep it (forkKeptIDs)", fd.FullName())
			}
		}
	}
	walk((&corev1.Event{}).ProtoReflect().Descriptor())
	for _, m := range stored {
		walk(m.ProtoReflect().Descriptor())
	}
	for name := range renamed {
		if !used[name] {
			t.Errorf("%s is renamed in a copy, but is no string of an event or of a stored row", name)
		}
	}
}

func TestRowsAreRenamed(t *testing.T) {
	agent, ev, ses := ids.New("agt"), ids.New("evt"), ids.New("ses")
	event, session := ids.In(agent, ev), ids.In(agent, ses)
	text := "see " + ev
	question := func(id string) *publicv1.Item {
		return &publicv1.Item{Id: id, TurnId: proto.String("trn_1"), Data: &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
			SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: ev, Prompt: text}}}}}}
	}
	input := &publicv1.Item{Id: "msg_1", Message: &corev1.Message{Id: "msg_1"}, Actor: &corev1.Actor{Kind: "user", Id: &ev}}
	for _, c := range []struct {
		name       string
		kind       ChangeKind
		id, copy   string
		data, want proto.Message
	}{
		{"a session", ChangeSession, ses, session,
			&viewv1.Session{OpenedBy: ev,
				Daemon: &linkv1.SessionState{MainTurn: &linkv1.MainTurn{TurnId: "trn_1", Stop: &linkv1.TurnStop{EventId: ev}, End: &linkv1.TurnEnd{EventId: ev}}, SandboxChange: &linkv1.SandboxChange{EventId: ev}}},
			&viewv1.Session{OpenedBy: event,
				Daemon: &linkv1.SessionState{MainTurn: &linkv1.MainTurn{TurnId: "trn_1", Stop: &linkv1.TurnStop{EventId: event}, End: &linkv1.TurnEnd{EventId: event}}, SandboxChange: &linkv1.SandboxChange{EventId: event}}}},
		{"a question", ChangeItem, ev, event, question(ev), question(event)},
		{"a turn", ChangeTurn, "trn_1", "trn_1", &viewv1.Turn{Turn: &publicv1.Turn{Id: "trn_1", Error: &corev1.HarnessError{Message: text}}},
			&viewv1.Turn{Turn: &publicv1.Turn{Id: "trn_1", Error: &corev1.HarnessError{Message: text}}}},
		{"a task", ChangeTask, "bash_1", "bash_1", &publicv1.Task{Id: "bash_1", Command: &text}, &publicv1.Task{Id: "bash_1", Command: &text}},
		{"an input", ChangeItem, "msg_1", "msg_1", input, input},
	} {
		data, err := binary.Marshal(c.data)
		if err != nil {
			t.Fatal(err)
		}
		r := Row{Kind: c.kind, ID: c.id, Data: data}
		r.Rename(agent)
		got := c.want.ProtoReflect().New().Interface()
		if err := proto.Unmarshal(r.Data, got); err != nil || r.ID != c.copy || !proto.Equal(got, c.want) {
			t.Errorf("%s has the id %s in the copy, want %s, and the data\n%v, want\n%v (%v)", c.name, r.ID, c.copy, got, c.want, err)
		}
	}
	r := Row{Kind: ChangeTurn, ID: "trn_1", Data: []byte("no turn")}
	if r.Rename(agent); r.ID != "trn_1" || string(r.Data) != "no turn" {
		t.Errorf("a row without data that can be read became %+v", r)
	}
}
