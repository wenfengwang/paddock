// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

const (
	randomThread = `$(main|main|%k)`
	randomPiece  = `$("index":0,"text":"t"|"index":1,"text":"t","reasoning":true)`
	randomText   = `{"index":0,"text":"$(hi|)"}`
	randomReason = `{"index":1,"text":"hm","reasoning":true}`
	randomCall   = `{"index":2,"call":{"id":"%C","name":"$(Bash|mcp__x__y|new)","arguments":$({"a":1}|null)}}`
	randomEnd    = `{"outcome":$("completed"|"completed"|"stopped"|"failed","err":{"message":"no"}|"failed","err":{"kind":"rate_limited","message":"slow","httpStatus":429}),"pending":$(false|false|true)}`
)

func randomEvent(thread, kind, data string) string {
	return `{"event":{"threadId":"` + thread + `","turnId":"%m","type":"` + kind + `","data":` + data + `}}`
}

var randomLines = []string{
	`{"event":{"threadId":"main","turnId":"%M","type":"turnStarted","data":{"conversationId":"$(s|s|)","triggers":$(null|[{"kind":"task","id":"%t","outcome":"completed"}])}}}`,
	randomEvent("main", "turnEnded", randomEnd),
	randomEvent("main", "turnEnded", randomEnd),
	randomEvent("%K", "turnStarted", `{"child":{"spawnedBy":"%c","prompt":"look","background":$(true|false)}}`),
	randomEvent("%k", "turnStarted", `{"via":"%c","child":$(null|{"prompt":"again"})}`),
	randomEvent("%k", "turnEnded", randomEnd),
	randomEvent(randomThread, "modelDelta", `{"step":$(1|%i),`+randomPiece+`}`),
	randomEvent(randomThread, "modelDelta", `{"step":%i,`+randomPiece+`}`),
	randomEvent(randomThread, "modelRetrying", `{"step":%i,"attempt":$(1|2),"err":{"kind":"$(rate_limited|model_unavailable)","message":"$(slow|)"}}`),
	randomEvent(randomThread, "modelOutput", `{"step":$(1|%i),"output":$(null|[`+randomText+`]|[`+randomReason+`,`+randomText+`]|[`+randomText+`,`+randomCall+`]|[`+randomCall+`]),"stopReason":"$(stop|)"}`),
	randomEvent(randomThread, "toolFinished", `{"name":"$(Bash|new)","callId":"%c","output":"$(out|)","isError":$(true|false)}`),
	randomEvent("main", "questionAsked", `{"callId":"%c","questions":$([]|[{"id":"q","prompt":"?","options":[{"id":"a","label":"A"}]}]|[{"id":"q","prompt":"?","freeText":true}])}`),
	randomEvent(randomThread, "compactionStarted", `{"context":{"compacting":true}}`),
	randomEvent(randomThread, "compacted", `{"manual":$(true|false),"tokensBefore":$(null|900)}`),
	randomEvent("main", "taskChanged", `{"task":{"id":"%T","command":"x","state":"running"}}`),
	randomEvent("main", "taskChanged", `{"task":{"id":"%t","state":"$(running|completed|stopped|failed)","exitCode":$(null|0|1),"output":$(null|{"text":"out","totalBytes":3})},"pending":$(false|false|true)}`),
	`{"id":"$(1|%i|%n|stop|answer|)","error":"$(|no)","refused":$(true|false),"lost":$(false|false|true)}`,
	`$([]|null|"x"|5|{}|{"event":null}|{"event":5}|{"event":{"type":"new","data":{}}}|{"event":{"type":"turnStarted"}}|{"event":{"threadId":"main","type":"turnEnded","data":null}}|{"snapshot":null}|{"id":5})`,
}

func randomReply(request []byte) string {
	var r struct{ ID, Op string }
	_ = json.Unmarshal(request, &r)
	id := `{"id":"` + r.ID + `"`
	switch r.Op {
	case "start", "compact":
		begins := id + `,"event":{"threadId":"main","turnId":"%M","type":"turnStarted","data":{"conversationId":"s"}}}`
		return `$(` + begins + `|` + begins + `|` + id + `,"error":"no"}|` + id + `,"error":"operation refused","refused":true})`
	case "snapshot":
		return id + `,"snapshot":{"model":"$(m|)","threads":[{"id":"%k","state":"idle"}],"tasks":[{"id":"%t","state":"running"}]}}`
	default:
		return `$(` + id + `}|` + id + `}|` + id + `,"error":"no","refused":$(true|false)})`
	}
}

func TestRandomLines(t *testing.T) {
	adaptertest.Random{Capabilities: Capabilities(), Lines: randomLines, Reply: randomReply, Thread: "%k", Task: "%t",
		Ignore: []string{"add up to"},
		Open: func(t *testing.T, c adaptercore.HarnessConfig) adaptertest.Fed {
			a := onCat(t, launch(t, nil), &corev1.Config{}, c)
			return adaptertest.Fed{Adapter: a, Holder: &a.Harness, Handle: a.handle}
		}}.Run(t)
}

func describe(events []adapter.Event) []string {
	var out []string
	for _, ev := range events {
		what := fmt.Sprintf("%T", ev.Data)
		switch d := ev.Data.(type) {
		case threadStarted:
			what = "begins"
		case threadEnded:
			what = "ends " + d.Outcome
		case turnStarted:
			what = "turn"
		case turnEnded:
			what = "turn " + d.Outcome
		case taskStarted:
			what = "task " + d.TaskId
		case taskEnded:
			what = "task " + d.TaskId + " " + d.Outcome
		case partial:
			what = "piece"
		case created:
			what = "message"
		}
		out = append(out, ev.ThreadID+" "+what)
	}
	return out
}

func TestAnIDHasOneRecord(t *testing.T) {
	type line struct {
		thread string
		data   core.EventData
	}
	begins, goesOn := line{"c", core.TurnStarted{Child: &core.Thread{ID: "c"}}}, line{"c", core.TurnStarted{Child: &core.Thread{ID: "c"}, Via: "call"}}
	turn := func(thread, outcome string) line { return line{thread, core.TurnEnded{Outcome: outcome}} }
	piece := func(thread string) line { return line{thread, core.ModelDelta{Step: 1, Delta: core.Delta{Text: "hi"}}} }
	task := func(state string) line { return line{"main", core.TaskChanged{Task: core.Task{ID: "t", State: state}}} }
	for _, c := range []struct {
		name  string
		lines []line
		want  []string
	}{
		{"a child begins once and goes on after each completed turn", []line{begins, begins, turn("c", "completed"), piece("c"), goesOn, piece("c"), turn("c", "completed"), turn("c", "completed")},
			[]string{"c begins", "c turn", "c turn completed", "c turn", "c piece", "c turn completed"}},
		{"a child that has ended does not come back", []line{begins, turn("c", "stopped"), goesOn, piece("c"), begins, turn("c", "completed")},
			[]string{"c begins", "c turn", "c turn stopped", "c ends stopped"}},
		{"a child that nobody has begun", []line{{"c", core.TurnStarted{Via: "call"}}, piece("c"), turn("c", "completed")}, nil},
		{"a task that has ended does not come back", []line{task("running"), task("running"), task("completed"), task("running"), task("failed")},
			[]string{"main task t", "main task t completed"}},
		{"a turn begins and ends once", []line{{"main", core.TurnStarted{}}, {"main", core.TurnStarted{}}, turn("main", "completed"), turn("main", "completed"), piece("main")},
			[]string{"main turn", "main turn completed"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := feed(t, launch(t, nil), &corev1.Config{})
			var got []string
			for _, l := range c.lines {
				got = append(got, describe(f.event(l.thread, "turn", l.data))...)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("reported %q, want %q", got, c.want)
			}
		})
	}
}

// The harness begins a turn for background results while a start is on its way, and refuses the start. Whichever comes
// first, the messages go back once and the harness's own turn is reported.
func TestAStartThatCrossesATurnOfTheHarness(t *testing.T) {
	for _, first := range []string{"the refusal", "the turn"} {
		t.Run(first+" comes first", func(t *testing.T) {
			f := feed(t, launch(t, nil), &corev1.Config{})
			start := func(id string) harness.Command {
				t.Helper()
				check(t, f.StartTurn([]adapter.Message{{Message: &corev1.Message{Id: id, Kind: string(types.KindUserText)}}}))
				return <-f.sent
			}
			cmd := start("m1")
			if cmd.Op != "start" || cmd.TurnID != "" {
				t.Fatalf("sent %+v", cmd)
			}
			lines := []harness.Frame{{ID: cmd.ID, Error: "operation refused", Refused: true},
				{Event: &core.Event{ThreadID: "main", TurnID: "own", Data: core.TurnStarted{Triggers: []core.Trigger{{Kind: "task", ID: "t", Outcome: "completed"}}}}}}
			if first == "the turn" {
				slices.Reverse(lines)
			}
			got := append(f.line(lines[0]), f.line(lines[1])...)
			if len(got) != 2 || !proto.Equal(got[0].Data, &corev1.MessageAcceptedData{MessageId: "m1"}) || !errors.Is(got[0].Err, adapter.ErrTurnRunning) ||
				is[turnStarted](t, got[1], "main").GetOrigin() != "harness" {
				t.Fatalf("reported %+v", got)
			}
			f.event("main", "own", core.TurnEnded{Outcome: "completed"})
			if cmd = start("m1"); cmd.TurnID != "own" {
				t.Fatalf("the next start names %q as the last turn", cmd.TurnID)
			}
			got = f.line(harness.Frame{ID: cmd.ID, Event: &core.Event{ThreadID: "main", TurnID: "asked", Data: core.TurnStarted{ConversationID: "s"}}})
			if len(got) != 3 || is[threadStarted](t, got[0], "main").GetHarnessSessionId() != "s" || is[turnStarted](t, got[1], "main").GetOrigin() != "user" ||
				is[accepted](t, got[2], "main").MessageId != "m1" || got[2].Err != nil {
				t.Fatalf("reported %+v", got)
			}
		})
	}
}

// A turn can end while a steer is on its way. The daemon gives the message to the next turn, which the late refusal of
// the steer does not concern.
func TestALateRefusalOfASteer(t *testing.T) {
	f := feed(t, launch(t, nil), &corev1.Config{})
	msg := adapter.Message{Message: &corev1.Message{Id: "m1", Kind: string(types.KindUserText)}}
	f.event("main", "one", core.TurnStarted{})
	check(t, f.Deliver(msg))
	steer := <-f.sent
	if got := f.event("main", "one", core.TurnEnded{Outcome: "completed"}); len(got) != 2 || is[accepted](t, got[0], "main").MessageId != "m1" || got[0].Err == nil {
		t.Fatalf("reported %+v, want the refusal of the steer before the end", got)
	}
	check(t, f.StartTurn([]adapter.Message{msg}))
	start := <-f.sent
	if got := f.line(harness.Frame{ID: steer.ID, Error: "operation refused", Refused: true}); len(got) != 0 {
		t.Fatalf("the late refusal reported %+v", got)
	}
	got := f.line(harness.Frame{ID: start.ID, Event: &core.Event{ThreadID: "main", TurnID: "two", Data: core.TurnStarted{}}})
	if len(got) != 2 || is[accepted](t, got[1], "main").MessageId != "m1" || got[1].Err != nil {
		t.Fatalf("reported %+v", got)
	}
}
