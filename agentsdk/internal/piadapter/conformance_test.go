// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentsdk-piadapter-fake-")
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

func TestConformance(t *testing.T) {
	adaptertest.Run(t, adaptertest.Harness{
		Capabilities: Capabilities(),
		Use: func(t *testing.T, s adaptertest.Scenario) (adaptertest.Config, *corev1.Config) {
			return configOf(useScenario(t, s).launch()), &corev1.Config{}
		},
		UseEndpoint: func(t *testing.T, e *adapter.ModelEndpoint) (adaptertest.Config, *corev1.Config) {
			env := newPiEnv(t)
			env.endpoint, e.ProviderProtocols = e, map[string]string{"anthropic": "anthropic"}
			env.script(t)
			return configOf(env.launch()), &corev1.Config{Model: ptr("anthropic/conformance")}
		},
		Process:          fakeharness.Process,
		Unsupported:      []string{"smallModel", "rules", "marketplaces.conformance", "speed"},
		UnsupportedModes: []types.PermissionMode{types.PermissionAuto, types.PermissionWorkspace},
		Questions:        conformanceQuestions,
		Commands:         conformanceCommands,
		Effort:           types.EffortHigh,
		NoEffort:         types.EffortMax,
		Credential:       endpointTokenEnv,
		QuietFailure:     "Pi aborted the run without a stop.",
	})
}

func configOf(l adaptercore.Launch) adaptertest.Config {
	return adaptertest.Of(l, Open, Refuse, ConversationFile)
}

func ptr[T any](v T) *T { return &v }

var conformanceQuestions = []*corev1.Question{
	{Id: "lib", Header: ptr("Library"), Prompt: "Which library?", FreeText: true,
		Options: []*corev1.QuestionOption{{Id: "df", Label: "date-fns", Description: ptr("Small")}, {Id: "mo", Label: "moment"}}},
	{Id: "name", Prompt: "Your name?", FreeText: true},
}

var conformanceCommands = []*corev1.Command{
	{Name: "fix-tests", Description: ptr("Fix failing tests"), Scope: ptr(string(types.ScopeProject))},
	{Name: "skill:review", Description: ptr("Reviews"), Scope: ptr(string(types.ScopeHome))},
	{Name: "x"},
}

const askArgs = `{"questions":[{"id":"lib","header":"Library","prompt":"Which library?","options":[{"id":"df","label":"date-fns","description":"Small"},{"id":"mo","label":"moment"}],"freeText":true},{"id":"name","prompt":"Your name?"}]}`

func (tr *traffic) askUser() {
	placeholder, _ := json.Marshal(`{"toolCallId":"call-ask","questions":` + askArgs[len(`{"questions":`):len(askArgs)-1] + `}`)
	tr.recv(
		`{"type":"message_start","message":{"role":"assistant","content":[],"stopReason":"pending","timestamp":2000}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-ask","name":"ask_user","arguments":`+askArgs+`}],"stopReason":"toolUse","timestamp":2000}}`,
		`{"type":"tool_execution_start","toolCallId":"call-ask","toolName":"ask_user","args":`+askArgs+`}`,
		`{"type":"extension_ui_request","id":"ui-1","method":"input","title":"paddock.ask_user","placeholder":`+string(placeholder)+`}`,
	)
}

func (tr *traffic) askResult(text string) {
	tr.recv(
		`{"type":"tool_execution_end","toolCallId":"call-ask","toolName":"ask_user","isError":false}`,
		fmt.Sprintf(`{"type":"message_start","message":{"role":"toolResult","toolCallId":"call-ask","toolName":"ask_user","content":[{"type":"text","text":%q}],"timestamp":2100}}`, text),
		fmt.Sprintf(`{"type":"message_end","message":{"role":"toolResult","toolCallId":"call-ask","toolName":"ask_user","content":[{"type":"text","text":%q}],"timestamp":2100}}`, text),
	)
}

// traffic is a scripted exchange in Pi's RPC protocol.
type traffic []fakeharness.TrafficLine

func (tr *traffic) send(line string) {
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirSend, Line: []byte(line)})
}

func (tr *traffic) recv(lines ...string) {
	for _, l := range lines {
		*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirRecv, Line: []byte(l)})
	}
}

// prompt scripts an accepted prompt, with which Pi begins to write the conversation.
func (tr *traffic) prompt() {
	tr.send(`{"id":"p1","type":"prompt"}`)
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirFile, Line: []byte(`{"path":"@SESSIONS@/2026_@SESSION_ID@.jsonl","data":{}}`)})
	tr.recv(`{"id":"p1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`)
}

func (tr *traffic) runStart() {
	tr.recv(`{"type":"agent_start"}`, `{"type":"turn_start"}`,
		`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":"first"}],"timestamp":1000}}`,
		`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"first"}],"timestamp":1000}}`)
}

func (tr *traffic) reply(ts int, text string) {
	tr.recv(
		fmt.Sprintf(`{"type":"message_start","message":{"role":"assistant","content":[],"stopReason":"pending","timestamp":%d}}`, ts),
		fmt.Sprintf(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":%q}}`, text[:len(text)/2]),
		fmt.Sprintf(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":%q}}`, text[len(text)/2:]),
		fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}],"stopReason":"stop","usage":{"input":5,"output":2,"cacheRead":1,"cacheWrite":0,"totalTokens":8,"cost":{"total":0.01}},"timestamp":%d}}`, text, ts),
	)
}

// steer scripts a steer that Pi queues.
func (tr *traffic) steer(id, text string) {
	tr.send(fmt.Sprintf(`{"id":%q,"type":"steer"}`, id))
	tr.recv(fmt.Sprintf(`{"type":"queue_update","steering":[%q],"followUp":[]}`, text),
		fmt.Sprintf(`{"id":%q,"type":"response","command":"steer","success":true,"data":{"disposition":"queued"}}`, id))
}

// steerTaken scripts the queued steer entering the run.
func (tr *traffic) steerTaken(text string) {
	tr.recv(`{"type":"queue_update","steering":[],"followUp":[]}`,
		fmt.Sprintf(`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":%q}],"timestamp":1500}}`, text),
		fmt.Sprintf(`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":%q}],"timestamp":1500}}`, text))
}

func (tr *traffic) settled(aborted bool) {
	tr.recv(`{"type":"turn_end"}`, `{"type":"agent_end","messages":[],"willRetry":false}`,
		fmt.Sprintf(`{"type":"agent_settled","aborted":%t}`, aborted))
}

const compactResult = `{"summary":"Earlier work","firstKeptEntryId":"e1","tokensBefore":2340,"estimatedTokensAfter":1472,"usage":{"input":2000,"output":300,"cacheRead":10,"cacheWrite":0,"totalTokens":2310,"cost":{"total":0.02}}}`

// piEnv is a test's Pi home and working directory.
type piEnv struct {
	home, work string
	stopGrace  time.Duration
	endpoint   *adapter.ModelEndpoint
}

func newPiEnv(t *testing.T) piEnv {
	t.Helper()
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return piEnv{home: t.TempDir(), work: work, stopGrace: 300 * time.Millisecond}
}

// writeSession writes a session file for id.
func (e piEnv) writeSession(t *testing.T, id string, lines ...string) string {
	t.Helper()
	dir := conversations(e.home, e.work)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "2026-01-01T00-00-00-000Z_"+id+".jsonl")
	data := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T00:00:00.000Z","cwd":%q}`+"\n", id, e.work)
	for _, l := range lines {
		data += l + "\n"
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func (e piEnv) launch() adaptercore.Launch {
	return adaptercore.Launch{Launch: adapter.Launch{WorkDir: e.work, Home: e.home, Model: e.endpoint},
		Testing: adaptercore.Testing{StopGrace: e.stopGrace, CloseGrace: 2 * time.Second}}
}

func (e piEnv) open(t *testing.T, invs ...fakeharness.Invocation) (*session, fakeharness.State) {
	return e.openWith(t, adapter.Options{}, &corev1.Config{}, invs...)
}

func (e piEnv) openWith(t *testing.T, o adapter.Options, now *corev1.Config, invs ...fakeharness.Invocation) (*session, fakeharness.State) {
	t.Helper()
	state := e.script(t, invs...)
	return openWith(t, e.launch(), o, now), state
}

// session is one of Pi, as the daemon has it.
type session struct {
	*adaptertest.Session
	t *testing.T
}

func openWith(t *testing.T, l adaptercore.Launch, o adapter.Options, now *corev1.Config) *session {
	return &session{adaptertest.NewSession(t, configOf(l), o, now), t}
}

// pi is the one that was opened last. The first one is opened here.
func (s *session) pi() *Adapter {
	s.t.Helper()
	if s.Adapter == nil {
		s.runs()
	}
	return s.Adapter.(*Adapter)
}

// runs has a Pi run with the settings, and returns those that it refuses.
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
	if err := s.StartTurn(userMsg(id, "first")); err != nil {
		s.t.Fatal(err)
	}
}

// conversation is the one that Pi was opened with or has reported.
func (s *session) conversation() string {
	s.t.Helper()
	s.pi()
	if threads := s.Works().Threads; len(threads) != 1 || threads[0].Id != types.MainThreadID {
		s.t.Fatalf("Threads = %+v, want only the main thread", threads)
	}
	return *cmp.Or(s.Options.Conversation, new(string))
}

// script has Pi answer what an adapter asks at each start and before each turn, unless the test says what it answers.
// Without invocations the test does not care how often Pi starts.
func (e piEnv) script(t *testing.T, invs ...fakeharness.Invocation) fakeharness.State {
	t.Helper()
	if len(invs) == 0 {
		invs = make([]fakeharness.Invocation, 9)
	}
	for i := range invs {
		answers := map[string]json.RawMessage{
			"get_state":                     json.RawMessage(`{"model":{"id":"anthropic/conformance","provider":"paddock","contextWindow":200000},"thinkingLevel":"high"}`),
			"get_session_stats":             json.RawMessage(`{}`),
			"get_commands":                  json.RawMessage(`{"commands":[]}`),
			"get_available_thinking_levels": json.RawMessage(`{"levels":["low","medium","high"]}`),
			"set_thinking_level":            json.RawMessage(`null`),
		}
		maps.Copy(answers, invs[i].Answers)
		invs[i].Answers = answers
	}
	return fakeharness.Use(t, fakeBin, fakeharness.Script{Invocations: invs,
		Substitutions: map[string]string{"@SESSIONS@": conversations(e.home, e.work)}, ArgSubstitutions: map[string][]string{"@SESSION_ID@": {"--session-id"}}})
}

func invocation(t *testing.T, tr traffic) fakeharness.Invocation {
	t.Helper()
	inv := fakeharness.Invocation{Traffic: filepath.Join(t.TempDir(), "traffic.jsonl")}
	fakeharness.WriteTraffic(t, inv.Traffic, tr)
	return inv
}

// useScenario puts Pi's end of a scenario in place.
func useScenario(t *testing.T, s adaptertest.Scenario) piEnv {
	env := newPiEnv(t)
	var tr traffic
	with := func(first fakeharness.Invocation) piEnv {
		env.script(t, first, invocation(t, turn()))
		return env
	}
	switch s {
	case adaptertest.ScenarioTurn:
		tr.prompt()
		tr.runStart()
		tr.reply(2000, "Hello")
		tr.recv(`{"type":"brand_new_event","detail":1}`)
		tr.settled(false)
	case adaptertest.ScenarioTurnRejected:
		tr.send(`{"id":"p1","type":"prompt"}`)
		tr.recv(`{"id":"p1","type":"response","command":"prompt","success":false,"error":"No API key found for anthropic"}`)
	case adaptertest.ScenarioDeliver:
		tr.prompt()
		tr.runStart()
		tr.steer("s1", "also this")
		tr.steerTaken("also this")
		tr.reply(2000, "noted")
		tr.settled(false)
	case adaptertest.ScenarioDeliverRefused:
		tr.prompt()
		tr.runStart()
		tr.send(`{"id":"s1","type":"steer"}`)
		tr.recv(`{"id":"s1","type":"response","command":"steer","success":false,"error":"Extension command \"/x\" cannot be queued"}`)
		tr.reply(2000, "done")
		tr.settled(false)
	case adaptertest.ScenarioStop:
		tr.prompt()
		tr.runStart()
		tr.recv(`{"type":"message_start","message":{"role":"assistant","content":[],"stopReason":"pending","timestamp":2000}}`,
			`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"Work"}}`)
		tr.send(`{"type":"abort"}`)
		tr.recv(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Work"}],"stopReason":"aborted","errorMessage":"Request was aborted","timestamp":2000}}`)
		tr.settled(true)
		tr.recv(`{"type":"response","command":"abort","success":true}`)
	case adaptertest.ScenarioStopIgnored:
		tr.prompt()
		tr.runStart()
		inv := invocation(t, tr)
		inv.HangAfter = &fakeharness.Hang{Lines: 5, OnInterrupt: fakeharness.OnInterruptIgnore}
		return with(inv)
	case adaptertest.ScenarioExitMidTurn, adaptertest.ScenarioExitAfterAccept:
		tr.prompt()
		lines := 1
		if s == adaptertest.ScenarioExitMidTurn {
			tr.runStart()
			lines = 5
		}
		inv := invocation(t, tr)
		inv.CrashAfter = &fakeharness.Crash{Lines: lines, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
		return with(inv)
	case adaptertest.ScenarioOpenFails:
		env.writeSession(t, adaptertest.SessionID)
		tr.recv(`{"type":"session_info_changed"}`)
		inv := invocation(t, tr)
		inv.CrashAfter = &fakeharness.Crash{Lines: 1, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
		return with(inv)
	case adaptertest.ScenarioFailedQuietly:
		tr.prompt()
		tr.runStart()
		tr.settled(true)
	case adaptertest.ScenarioReopen:
		env.writeSession(t, adaptertest.SessionID,
			`{"type":"message","id":"a1","parentId":null,"timestamp":"x","message":{"role":"user","content":"hi","timestamp":1}}`)
		tr.prompt()
		tr.runStart()
		tr.reply(2000, "again")
		tr.settled(false)
	case adaptertest.ScenarioResumeLost:
		env.writeSession(t, "other-session")
	case adaptertest.ScenarioUntypedError:
		tr.prompt()
		tr.runStart()
		tr.recv(`{"type":"message_start","message":{"role":"assistant","content":[],"timestamp":3}}`,
			`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"`+adaptertest.UntypedError+`","timestamp":3}}`)
		tr.settled(false)
	case adaptertest.ScenarioIdleChild:
	case adaptertest.ScenarioConfig:
	case adaptertest.ScenarioQuestion:
		tr.prompt()
		tr.runStart()
		tr.askUser()
		tr.send(`{"type":"extension_ui_response"}`)
		tr.askResult("Which library? date-fns\nYour name? conformance")
		tr.reply(3000, "Thanks")
		tr.settled(false)
	case adaptertest.ScenarioQuestionStop:
		tr.prompt()
		tr.runStart()
		tr.askUser()
		tr.send(`{"type":"abort"}`)
		tr.askResult("The questions were not answered.")
		tr.settled(true)
		tr.recv(`{"type":"response","command":"abort","success":true}`)
	case adaptertest.ScenarioPlan:
		tr.prompt()
		tr.runStart()
		tr.reply(2000, "No plan tool")
		tr.settled(false)
	case adaptertest.ScenarioCommands:
		tr.send(`{"id":"c1","type":"get_commands"}`)
		tr.recv(`{"id":"c1","type":"response","command":"get_commands","success":true,"data":{"commands":[` +
			`{"name":"fix-tests","description":"Fix failing tests","source":"prompt","sourceInfo":{"path":"/w/.pi/prompts/fix-tests.md","source":"local","scope":"project","origin":"top-level"}},` +
			`{"name":"skill:review","description":"Reviews","source":"skill","sourceInfo":{"path":"/h/skills/review/SKILL.md","source":"local","scope":"user","origin":"top-level"}},` +
			`{"name":"x","source":"extension"}]}}`)
	case adaptertest.ScenarioCompact:
		tr.send(`{"id":"k1","type":"compact"}`)
		tr.recv(`{"type":"compaction_start","reason":"manual"}`,
			`{"type":"compaction_end","reason":"manual","result":`+compactResult+`,"aborted":false,"willRetry":false}`,
			`{"id":"k1","type":"response","command":"compact","success":true,"data":`+compactResult+`}`)
	case adaptertest.ScenarioCompactEmpty:
		tr.send(`{"id":"k1","type":"compact"}`)
		tr.recv(`{"type":"compaction_start","reason":"manual"}`,
			`{"type":"compaction_end","reason":"manual","aborted":false,"willRetry":false,"errorMessage":"Compaction failed: Nothing to compact (session too small)"}`,
			`{"id":"k1","type":"response","command":"compact","success":false,"error":"Nothing to compact (session too small)"}`)
	case adaptertest.ScenarioCompactStop:
		tr.send(`{"id":"k1","type":"compact"}`)
		tr.recv(`{"type":"compaction_start","reason":"manual"}`)
		tr.send(`{"type":"abort"}`)
		tr.recv(`{"type":"compaction_end","reason":"manual","aborted":true,"willRetry":false}`,
			`{"id":"k1","type":"response","command":"compact","success":false,"error":"Compaction cancelled"}`,
			`{"type":"response","command":"abort","success":true}`)
	default:
		t.Fatalf("no script for scenario %s", s)
	}
	var invs []fakeharness.Invocation
	if len(tr) > 0 {
		invs = append(invs, invocation(t, tr))
	}
	env.script(t, invs...)
	return env
}
