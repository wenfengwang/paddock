// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type (
	threadStarted  = *corev1.SessionThreadStartedData
	threadEnded    = *corev1.SessionThreadEndedData
	turnStarted    = *corev1.SessionTurnStartedData
	turnEnded      = *corev1.SessionTurnEndedData
	created        = *corev1.MessageCreatedData
	partial        = *corev1.MessagePartialData
	progress       = *corev1.MessageProgressData
	taskStarted    = *corev1.SessionTaskStartedData
	taskEnded      = *corev1.SessionTaskEndedData
	errorRaised    = *corev1.SessionErrorRaisedData
	compacted      = *corev1.SessionContextCompactedData
	harnessChanged = *corev1.SessionHarnessChangedData
	harnessEmitted = *corev1.SessionHarnessEmittedData
	questionAsked  = *corev1.SessionQuestionAskedData
)

func ofType[T proto.Message](events []adapter.Event) []T { return adaptertest.OfType[T](events) }

func endOf(ev adapter.Event) types.Outcome { return adaptertest.EndOf(ev) }

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentsdk-codexadapter-fake-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := fakeharness.Build(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	fakeBin = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// script is the scripted app-server traffic of one invocation, written as
// "send <request>" and "recv <line>" with JSON that may use single quotes
// for readability.
type script struct {
	lines   []fakeharness.TrafficLine
	answers map[string]json.RawMessage
	hang    *fakeharness.Hang
	crash   *fakeharness.Crash
}

func newScript() *script {
	return &script{answers: maps.Clone(defaultAnswers)}
}

// defaultAnswers are those of a Codex with nothing in its files and nothing that runs.
var defaultAnswers = map[string]json.RawMessage{
	"thread/read":                     json.RawMessage(settings(mainThread, "gpt-test", `null`)),
	"thread/settings/update":          json.RawMessage(`{}`),
	"thread/start":                    json.RawMessage(strings.ReplaceAll(threadReply(mainThread), "'", `"`)),
	"thread/resume":                   json.RawMessage(strings.ReplaceAll(threadReply(mainThread), "'", `"`)),
	"initialize":                      json.RawMessage(`{"userAgent":"fake/0.162.1","codexHome":"/fake","platformFamily":"unix","platformOs":"linux"}`),
	"config/read":                     json.RawMessage(`{"config":{}}`),
	"config/batchWrite":               json.RawMessage(`{"status":"ok","version":"1","filePath":"/x"}`),
	"thread/loaded/list":              json.RawMessage(`{"data":["thr-main"],"nextCursor":null}`),
	"thread/queue/list":               json.RawMessage(`{"data":[]}`),
	"thread/goal/get":                 json.RawMessage(`{"goal":null}`),
	"thread/backgroundTerminals/list": json.RawMessage(`{"data":[],"nextCursor":null}`),
	"mcpServerStatus/list":            json.RawMessage(`{"data":[],"nextCursor":null}`),
	"plugin/list":                     json.RawMessage(`{"marketplaces":[]}`),
	"skills/list":                     json.RawMessage(`{"data":[]}`),
}

func (s *script) send(method string) *script {
	s.lines = append(s.lines, fakeharness.TrafficLine{Dir: fakeharness.DirSend,
		Line: json.RawMessage(fmt.Sprintf(`{"id":%q,"method":%q}`, "r"+fmt.Sprint(len(s.lines)), method))})
	return s
}

// reply answers the latest send.
func (s *script) reply(result string) *script {
	id := s.lastID()
	return s.recv(fmt.Sprintf(`{"id":%q,"result":%s}`, id, result))
}

// fail answers the latest send with a JSON-RPC error.
func (s *script) fail(msg string) *script {
	return s.recv(fmt.Sprintf(`{"id":%q,"error":{"code":-32600,"message":%q}}`, s.lastID(), msg))
}

func (s *script) lastID() string {
	for i := len(s.lines) - 1; i >= 0; i-- {
		if s.lines[i].Dir == fakeharness.DirSend {
			var m struct {
				ID string `json:"id"`
			}
			json.Unmarshal(s.lines[i].Line, &m)
			return m.ID
		}
	}
	panic("reply without a send")
}

func (s *script) recv(line string) *script {
	line = strings.ReplaceAll(line, "'", `"`)
	if !json.Valid([]byte(line)) {
		panic("invalid JSON: " + line)
	}
	s.lines = append(s.lines, fakeharness.TrafficLine{Dir: fakeharness.DirRecv, Line: json.RawMessage(line)})
	return s
}

// notify scripts a notification.
func (s *script) notify(method, params string) *script {
	return s.recv(fmt.Sprintf(`{"method":%q,"params":%s}`, method, params))
}

const (
	mainThread = "thr-main"
	childA     = "thr-a"
	childB     = "thr-b"
)

func settings(id, model, effort string) string {
	return fmt.Sprintf(`{"thread":{"id":%q,"model":%q,"reasoningEffort":%s,"status":{"type":"idle"}}}`, id, model, effort)
}

func threadReply(id string) string {
	return `{'thread':{'id':'` + id + `','createdAt':1796301899,'status':{'type':'idle'}},'model':'gpt-test','modelProvider':'openai','cwd':'/w',
		'approvalPolicy':'never','approvalsReviewer':'user','sandbox':{'type':'dangerFullAccess'},'instructionSources':['/w/AGENTS.md']}`
}

// started scripts thread/start and turn/start of turn t1 on the main thread.
func (s *script) started() *script {
	return s.send("thread/start").reply(threadReply(mainThread)).turn("t1")
}

// turn scripts turn/start of a turn on the main thread.
func (s *script) turn(id string) *script {
	return s.send("turn/start").reply(`{'turn':{'id':'`+id+`','items':[],'status':'inProgress'}}`).turnStarted(mainThread, id)
}

func (s *script) turnStarted(thread, turn string) *script {
	return s.notify("turn/started", `{'threadId':'`+thread+`','turn':{'id':'`+turn+`','items':[],'status':'inProgress'}}`)
}

func (s *script) turnCompleted(thread, turn, status string) *script {
	return s.notify("turn/completed", `{'threadId':'`+thread+`','turn':{'id':'`+turn+`','items':[],'status':'`+status+`','error':null,'durationMs':120}}`)
}

func (s *script) item(method, thread, turn, item string) *script {
	return s.notify(method, `{'threadId':'`+thread+`','turnId':'`+turn+`','item':`+item+`}`)
}

func (s *script) spawn(parent, turn, child, call string) *script {
	it := `{'type':'subAgentActivity','id':'` + call + `','kind':'started','agentThreadId':'` + child + `','agentPath':'/root/` + child + `','model':'gpt-test'}`
	return s.item("item/started", parent, turn, it).item("item/completed", parent, turn, it)
}

func (s *script) command(thread, turn, id, process, cmd string) *script {
	return s.item("item/started", thread, turn, `{'type':'commandExecution','id':'`+id+`','command':'/bin/bash -lc \u0027`+cmd+`\u0027','cwd':'/w','processId':'`+process+`','source':'unifiedExecStartup','status':'inProgress','commandActions':[],'aggregatedOutput':null,'exitCode':null,'durationMs':null}`)
}

func (s *script) commandDone(thread, turn, id, process, status string, exit int) *script {
	return s.item("item/completed", thread, turn, fmt.Sprintf(`{'type':'commandExecution','id':'%s','command':'sleep','cwd':'/w','processId':'%s','source':'unifiedExecStartup','status':'%s','commandActions':[],'aggregatedOutput':'out','exitCode':%d,'durationMs':5}`, id, process, status, exit))
}

func (s *script) steered(id string) *script {
	it := `{'type':'userMessage','id':'u-` + id + `','clientId':'` + id + `','content':[]}`
	return s.item("item/started", mainThread, "t1", it).item("item/completed", mainThread, "t1", it)
}

func (s *script) agentReply(text string) *script {
	return s.item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'m-`+text+`','text':'','phase':null}`).
		item("item/completed", mainThread, "t1", `{'type':'agentMessage','id':'m-`+text+`','text':'`+text+`','phase':null}`)
}

// use installs the script as the first app-server invocation and returns the
// fake's state directory.
func (s *script) use(t *testing.T, more ...*script) fakeharness.State {
	t.Helper()
	var invs []fakeharness.Invocation
	for i, sc := range append([]*script{s}, more...) {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("traffic-%d.jsonl", i+1))
		fakeharness.WriteTraffic(t, path, sc.lines)
		invs = append(invs, fakeharness.Invocation{Traffic: path, Answers: sc.answers, HangAfter: sc.hang, CrashAfter: sc.crash})
	}
	return fakeharness.Use(t, fakeBin, fakeharness.Script{Invocations: invs})
}

func writeRollout(t *testing.T, home, threadID string) {
	t.Helper()
	dir := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-01-02T03-04-05-"+threadID+".jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testLaunch(t *testing.T) adaptercore.Launch {
	return adaptercore.Launch{Launch: adapter.Launch{WorkDir: t.TempDir(), Home: t.TempDir()},
		Testing: adaptercore.Testing{StopGrace: 300 * time.Millisecond, CloseGrace: time.Second}}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

var text = adaptertest.Text

func compactMessage(id string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserCompact)}}
}

// session is one of Codex, as the daemon has it.
type session struct {
	*adaptertest.Session
	t      *testing.T
	launch adaptercore.Launch
}

func open(t *testing.T, l adaptercore.Launch) *session {
	return openWith(t, l, adapter.Options{}, &corev1.Config{})
}

func openWith(t *testing.T, l adaptercore.Launch, o adapter.Options, now *corev1.Config) *session {
	return &session{adaptertest.NewSession(t, configOf(l), o, now), t, l}
}

// codex is the one that was opened last. The first one is opened here.
func (s *session) codex() *Adapter {
	s.t.Helper()
	if s.Adapter == nil {
		s.runs()
	}
	return s.Adapter.(*Adapter)
}

// runs has a Codex run with the settings, and returns those that it refuses.
func (s *session) runs() adapter.Refused {
	s.t.Helper()
	refused, err := s.Settle()
	if err != nil {
		s.t.Fatal(err)
	}
	return refused
}

// give starts a turn with a message.
func (s *session) give(id string) {
	s.t.Helper()
	if err := s.StartTurn(text(id, "go")); err != nil {
		s.t.Fatal(err)
	}
}

// end waits for the end of the main thread's turn.
func (s *session) end() adapter.Event {
	s.t.Helper()
	return s.Next("end of the main thread's turn", on[turnEnded](types.MainThreadID))
}

// after is what Codex has reported when d is over.
func (s *session) after(d time.Duration) []adapter.Event {
	time.Sleep(d)
	return s.All()
}

// answerTo matches what became of a message.
func answerTo(id string) func(adapter.Event) bool {
	return func(ev adapter.Event) bool {
		d, is := ev.Data.(*corev1.MessageAcceptedData)
		return is && d.MessageId == id
	}
}

// on matches an event of one kind on a thread, or with "" on any.
func on[T proto.Message](thread string) func(adapter.Event) bool {
	return func(ev adapter.Event) bool {
		_, is := ev.Data.(T)
		return is && (thread == "" || ev.ThreadID == thread)
	}
}

// failure is why a turn failed that ev ends, or nil.
func failure(ev adapter.Event) *types.TurnError {
	if why := adaptertest.Failures([]adapter.Event{ev}); len(why) > 0 {
		return &why[0]
	}
	return nil
}

// received returns the requests the adapter sent to invocation n.
func received(t *testing.T, state fakeharness.State, n int) []map[string]json.RawMessage {
	t.Helper()
	var out []map[string]json.RawMessage
	for _, line := range state.Received(t, n) {
		var m map[string]json.RawMessage
		if json.Unmarshal(line, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// requests returns the params of the requests of method sent to invocation n.
func requests(t *testing.T, state fakeharness.State, n int, method string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range received(t, state, n) {
		var got string
		json.Unmarshal(m["method"], &got)
		if got == method {
			var params map[string]any
			json.Unmarshal(m["params"], &params)
			out = append(out, params)
		}
	}
	return out
}

// requested returns the params of the first request of method sent to
// invocation n.
func requested(t *testing.T, state fakeharness.State, n int, method string) map[string]any {
	t.Helper()
	all := requests(t, state, n, method)
	if len(all) == 0 {
		t.Fatalf("no %s request was sent", method)
	}
	return all[0]
}

// updates are the settings that the main thread was given.
func updates(t *testing.T, state fakeharness.State, n int) []map[string]any {
	t.Helper()
	all := requests(t, state, n, "thread/settings/update")
	for _, params := range all {
		delete(params, "threadId")
	}
	return all
}

func methods(t *testing.T, state fakeharness.State, n int) []string {
	t.Helper()
	var out []string
	for _, m := range received(t, state, n) {
		var got string
		json.Unmarshal(m["method"], &got)
		out = append(out, got)
	}
	return out
}

func waitMethod(t *testing.T, state fakeharness.State, method string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); len(requests(t, state, 1, method)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", method)
		}
	}
}
