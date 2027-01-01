// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	baseURLKey      = "ANTHROPIC_BASE_URL"
	capabilitiesKey = "CLAUDE_CODE_MODEL_CAPABILITIES"
	skipOrgCheckKey = "CLAUDE_CODE_SKIP_FAST_MODE_ORG_CHECK"
	compactKey      = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"
)

// models is an endpoint with what it says of three of them.
var models = &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t", Models: map[string]adapter.ModelInfo{
	"claude-opus-5-5":   {Protocol: "anthropic", Efforts: types.Efforts, Fast: true},
	"claude-sonnet-5-5": {Protocol: "anthropic", Efforts: types.Efforts},
	"claude-haiku-5-5":  {Protocol: "anthropic", Efforts: []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh}},
}}

// The events of the log, as these tests call them.
type (
	threadStarted  = *corev1.SessionThreadStartedData
	threadEnded    = *corev1.SessionThreadEndedData
	turnStarted    = *corev1.SessionTurnStartedData
	turnEnded      = *corev1.SessionTurnEndedData
	runEnded       = *corev1.SessionRunEndedData
	created        = *corev1.MessageCreatedData
	partial        = *corev1.MessagePartialData
	progress       = *corev1.MessageProgressData
	modelStopped   = *corev1.SessionModelMessageStoppedData
	taskStarted    = *corev1.SessionTaskStartedData
	taskEnded      = *corev1.SessionTaskEndedData
	errorRaised    = *corev1.SessionErrorRaisedData
	compacted      = *corev1.SessionContextCompactedData
	harnessChanged = *corev1.SessionHarnessChangedData
	harnessEmitted = *corev1.SessionHarnessEmittedData
	questionAsked  = *corev1.SessionQuestionAskedData
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentsdk-claude-fake-")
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

// traffic is one scripted Claude Code process: lines the adapter sends and
// lines the fake answers with.
type traffic []fakeharness.TrafficLine

func (tr *traffic) send(line string) {
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirSend, Line: []byte(line)})
}

func (tr *traffic) recv(line string) {
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirRecv, Line: []byte(line)})
}

func (tr *traffic) sendUser(id string) {
	tr.send(`{"type":"user","uuid":"` + id + `","message":{"role":"user","content":"x"}}`)
}

func (tr *traffic) control(subtype, reqID, response string) {
	tr.send(`{"type":"control_request","request_id":"` + reqID + `","request":{"subtype":"` + subtype + `"}}`)
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"` + reqID + `","response":` + response + `}}`)
}

func (tr *traffic) controlError(subtype, reqID, message string) {
	tr.send(`{"type":"control_request","request_id":"` + reqID + `","request":{"subtype":"` + subtype + `"}}`)
	tr.recv(`{"type":"control_response","response":{"subtype":"error","request_id":"` + reqID + `","error":"` + message + `"}}`)
}

func (tr *traffic) init() {
	tr.recv(`{"type":"system","subtype":"init","session_id":"@SESSION_ID@","model":"claude-test","permissionMode":"bypassPermissions","mcp_servers":[],"skills":[],"agents":[],"plugins":[]}`)
}

func (tr *traffic) echo(id string) {
	tr.recv(`{"type":"user","uuid":"` + id + `","isReplay":true,"parent_tool_use_id":null,"message":{"role":"user","content":"x"}}`)
}

func (tr *traffic) result(subtype string, ids ...string) {
	uuids, _ := json.Marshal(ids)
	isError := subtype != "success"
	tr.recv(fmt.Sprintf(`{"type":"result","subtype":%q,"is_error":%v,"result":"done","user_message_uuids":%s,"stop_reason":"end_turn","total_cost_usd":0.01,"num_turns":1,"duration_ms":10,"usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":1},"modelUsage":{"claude-test":{"contextWindow":200000}}}`, subtype, isError, uuids))
}

// env is one test's Claude Code environment: a config directory, a working
// directory and the fake's script.
type env struct {
	t     *testing.T
	home  string
	work  string
	invs  []fakeharness.Invocation
	state fakeharness.State

	testing adaptercore.Testing
}

func newEnv(t *testing.T) *env {
	look := fileLook
	fileLook = 150 * time.Millisecond
	t.Cleanup(func() { fileLook = look })
	return &env{t: t, home: t.TempDir(), work: t.TempDir(), testing: adaptercore.Testing{StopGrace: 300 * time.Millisecond, CloseGrace: time.Second}}
}

// process adds one scripted process to the script.
func (e *env) process(tr traffic, inv fakeharness.Invocation) {
	if len(tr) > 0 {
		inv.Traffic = filepath.Join(e.t.TempDir(), "traffic.jsonl")
		fakeharness.WriteTraffic(e.t, inv.Traffic, tr)
	}
	e.invs = append(e.invs, inv)
}

// session is one of Claude Code, as the daemon has it.
type session struct {
	*adaptertest.Session
	t      *testing.T
	e      *env
	launch adaptercore.Launch
	heard  int // so many of the changes of Claude Code were looked at
}

func sessionOf(t *testing.T, e *env, l adaptercore.Launch, o adapter.Options, now *corev1.Config) *session {
	return &session{Session: adaptertest.NewSession(t, adaptertest.Of(l, Open, Refuse, ConversationFile), o, now), t: t, e: e, launch: l}
}

// claude is the Claude Code that was opened last. The first one is opened here.
func (s *session) claude() *Adapter {
	s.t.Helper()
	if s.Adapter == nil {
		s.runs()
	}
	return s.Adapter.(*Adapter)
}

// runs is the process of a Claude Code that runs with the settings.
func (s *session) runs() *adaptercore.Process {
	s.t.Helper()
	if _, err := s.Settle(); err != nil {
		s.t.Fatal(err)
	}
	return s.claude().Process
}

// fails changes the settings of a Claude Code that cannot take them, and returns why.
func (s *session) fails(change func(now *corev1.Config)) error {
	s.t.Helper()
	kept := s.Now
	s.Now = proto.CloneOf(s.Now)
	change(s.Now)
	_, err := s.Settle()
	s.Now = kept
	return err
}

func (s *session) kill() {
	p := s.claude().Process
	p.Kill()
	<-p.Done()
}

func (s *session) state() adaptercore.State {
	a := s.claude()
	a.Lock()
	defer a.Unlock()
	return a.State
}

// conversation is the id of the one of the Claude Code that ran last.
func (s *session) conversation() string {
	a := s.claude()
	a.Lock()
	defer a.Unlock()
	return a.Conversation
}

func (e *env) open(l adapter.Launch) *session {
	e.t.Helper()
	return e.openWith(l, adapter.Options{}, &corev1.Config{})
}

func (e *env) openWith(l adapter.Launch, o adapter.Options, now *corev1.Config) *session {
	e.t.Helper()
	return sessionOf(e.t, e, e.launch(l), o, now)
}

// launch puts the fake with the script in the place of Claude Code.
func (e *env) launch(l adapter.Launch) adaptercore.Launch {
	e.t.Helper()
	e.state = fakeharness.Use(e.t, fakeBin, fakeharness.Script{
		Invocations:      e.invs,
		ArgSubstitutions: map[string][]string{"@SESSION_ID@": {"--session-id", "--resume"}},
		Substitutions:    map[string]string{"@WORKDIR@": e.work, "@WORKDIR_ENCODED@": EncodeWorkDir(e.work)},
	})
	l.WorkDir, l.Home = e.work, e.home
	return adaptercore.Launch{Launch: l, Testing: e.testing}
}

func (e *env) write(path, body string) {
	e.t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(body), 0o644)); err != nil {
		e.t.Fatal(err)
	}
}

// layerOf are the settings that process n was started with and given since, as Claude Code merges them.
func layerOf(t *testing.T, e *env, n int) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal([]byte(flag(e.state.Info(t, n).Args, "--settings")), &out); err != nil {
		t.Fatal(err)
	}
	for _, r := range requests(received(t, e, n), "apply_flag_settings") {
		for key, v := range r["settings"].(map[string]any) {
			have, both := out[key].(map[string]any)
			if now, is := v.(map[string]any); is && both && key != "sandbox" {
				maps.Copy(have, now)
			} else {
				out[key] = v
			}
		}
	}
	return out
}

// variablesOf are those that the process has had from settings.
func variablesOf(t *testing.T, e *env) (out map[string]any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.home, "variables"))
	if err := errors.Join(err, json.Unmarshal(data, &out)); err != nil {
		t.Fatal(err)
	}
	return out
}

func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func serverOf(t *testing.T, a *session, name string) *corev1.LiveMCPServer {
	t.Helper()
	servers := a.Live().McpServers.GetValues()
	i := slices.IndexFunc(servers, func(s *corev1.LiveMCPServer) bool { return s.Name == name })
	if i < 0 {
		t.Fatalf("no server %s in %v", name, servers)
	}
	return servers[i]
}

// writeTranscript writes the session transcript Claude Code would have.
func (e *env) writeTranscript(sessionID string, entries ...string) string {
	dir := filepath.Join(e.home, "projects", EncodeWorkDir(resolve(e.work)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	var data []byte
	for _, l := range entries {
		data = append(data, l...)
		data = append(data, '\n')
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return path
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

var text = adaptertest.Text

// on matches an event of the kind T on the thread, and on any one when that is "".
func on[T proto.Message](thread string) func(adapter.Event) bool {
	return func(ev adapter.Event) bool {
		_, is := ev.Data.(T)
		return is && (thread == "" || ev.ThreadID == thread)
	}
}

var endOf = adaptertest.EndOf

func mainTurnEnded(ev adapter.Event) bool {
	return on[turnEnded](types.MainThreadID)(ev)
}

func completed(ev adapter.Event) bool { return endOf(ev) == types.OutcomeCompleted }

func stopped(ev adapter.Event) bool { return endOf(ev) == types.OutcomeStopped }

func isFailed(ev adapter.Event) bool { return endOf(ev) == types.OutcomeFailed }

// failure is why the turn failed that ev ends.
func failure(ev adapter.Event) types.TurnError {
	if why := adaptertest.Failures([]adapter.Event{ev}); isFailed(ev) && len(why) > 0 {
		return why[0]
	}
	return types.TurnError{}
}

// streamed says whether pieces of the message came before it.
func streamed(events []adapter.Event, m created) bool {
	before := slices.IndexFunc(events, func(ev adapter.Event) bool { return ev.Data == proto.Message(m) })
	return slices.ContainsFunc(events[:before], func(ev adapter.Event) bool {
		p, is := ev.Data.(partial)
		return is && p.MessageId == m.Message.Id
	})
}

// taken are the messages that Claude Code took.
func taken(events []adapter.Event) (ids []string) {
	for _, ev := range events {
		if d, is := ev.Data.(*corev1.MessageAcceptedData); is && ev.Err == nil {
			ids = append(ids, d.MessageId)
		}
	}
	return ids
}

// raw is a value as JSON, with the keys of its objects in order.
func raw(v *structpb.Value) string {
	if v == nil {
		return ""
	}
	return string(mustJSON(v.AsInterface()))
}

func sorted(raw string) string {
	var v any
	if raw == "" || json.Unmarshal([]byte(raw), &v) != nil {
		return raw
	}
	return string(mustJSON(v))
}
