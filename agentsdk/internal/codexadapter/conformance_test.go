// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestConformance(t *testing.T) {
	adaptertest.Run(t, adaptertest.Harness{
		Capabilities: Capabilities(),
		Use: func(t *testing.T, sc adaptertest.Scenario) (adaptertest.Config, *corev1.Config) {
			return configOf(useScenario(t, sc)), &corev1.Config{}
		},
		UseEndpoint: func(t *testing.T, e *adapter.ModelEndpoint) (adaptertest.Config, *corev1.Config) {
			newScript().use(t)
			l := testLaunch(t)
			l.Model = e
			return configOf(l), &corev1.Config{}
		},
		Process:     fakeharness.Process,
		Unsupported: []string{"smallModel"},
		Effort:      types.EffortHigh,
		NoEffort:    types.EffortMax,
		Fast:        true,
		Credential:  endpointTokenEnv,
		Questions:   conformanceQuestions,
		Plan:        []*corev1.PlanItem{{Text: "Read the code", Status: string(types.PlanCompleted)}, {Text: "Write the fix", Status: string(types.PlanInProgress)}},
	})
}

func configOf(l adaptercore.Launch) adaptertest.Config {
	c := adaptertest.Of(l, Open, Refuse, ConversationFile)
	return c
}

var optional = adaptercore.Optional

var conformanceQuestions = []*corev1.Question{
	{Id: "lib", Header: optional("Library"), Prompt: "Which library?", FreeText: true,
		Options: []*corev1.QuestionOption{{Id: "date-fns", Label: "date-fns", Description: optional("Small")}, {Id: "moment", Label: "moment"}}},
	{Id: "name", Prompt: "Your name?", FreeText: true},
}

func (s *script) askUser() *script {
	return s.recv(`{'id':'srv-1','method':'item/tool/requestUserInput','params':{'threadId':'thr-main','turnId':'t1','itemId':'call-q','isBlocking':true,'questions':[` +
		`{'id':'lib','header':'Library','question':'Which library?','isOther':true,'isSecret':false,'options':[{'label':'date-fns','description':'Small'},{'label':'moment','description':''}]},` +
		`{'id':'name','header':'','question':'Your name?','isOther':false,'isSecret':false,'options':null}]}}`)
}

func (s *script) answered() *script {
	s.lines = append(s.lines, fakeharness.TrafficLine{Dir: fakeharness.DirSend, Line: json.RawMessage(`{"id":"srv-1","result":{}}`)})
	return s
}

// testModel is a model of the endpoint with three efforts and the fast speed.
func testModel(l adaptercore.Launch) adaptercore.Launch {
	l.Model = &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "tok", Models: map[string]adapter.ModelInfo{
		"gpt-test": {Efforts: []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh}, Fast: true}}}
	return l
}

// useScenario scripts a fake app-server with Codex's protocol for one
// conformance scenario.
func useScenario(t *testing.T, sc adaptertest.Scenario) adaptercore.Launch {
	s, l := newScript(), testLaunch(t)
	var more []*script
	again := func() {
		writeRollout(t, l.Home, mainThread)
		more = append(more, newScript().turn("t2").turnCompleted(mainThread, "t2", "completed"))
	}
	switch sc {
	case adaptertest.ScenarioTurn:
		s.started().
			item("item/started", mainThread, "t1", `{'type':'userMessage','id':'u1','clientId':'m1','content':[{'type':'text','text':'first'}]}`).
			item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'msg-1','text':'','phase':null}`).
			notify("item/agentMessage/delta", `{'threadId':'thr-main','turnId':'t1','itemId':'msg-1','delta':'Hel'}`).
			notify("item/agentMessage/delta", `{'threadId':'thr-main','turnId':'t1','itemId':'msg-1','delta':'lo'}`).
			notify("account/rateLimits/updated", `{'rateLimits':{'limitId':'codex'}}`).
			item("item/completed", mainThread, "t1", `{'type':'agentMessage','id':'msg-1','text':'Hello','phase':'final_answer'}`).
			notify("thread/tokenUsage/updated", `{'threadId':'thr-main','turnId':'t1','tokenUsage':{'total':{'totalTokens':12,'inputTokens':10,'cachedInputTokens':4,'outputTokens':2,'reasoningOutputTokens':0},'last':{'totalTokens':12,'inputTokens':10,'cachedInputTokens':4,'outputTokens':2,'reasoningOutputTokens':0},'modelContextWindow':258400}}`).
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioTurnRejected:
		s.send("turn/start").fail("thread is busy")
	case adaptertest.ScenarioDeliver:
		s.started().
			send("turn/steer").reply(`{'turnId':'t1'}`).
			steered("m2").
			agentReply("noted").
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioDeliverRefused:
		s.started().
			send("turn/steer").fail("cannot steer a review turn").
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioStop:
		// Child A runs a turn in the background. Child B's turn completes
		// and leaves command c1 running: a task. Both outlive the main turn.
		s.started().
			spawn(mainThread, "t1", childA, "call-a").
			turnStarted(childA, "ta1").
			item("item/started", childA, "ta1", `{'type':'reasoning','id':'r1','summary':[],'content':[]}`).
			notify("item/reasoning/summaryTextDelta", `{'threadId':'thr-a','turnId':'ta1','itemId':'r1','summaryIndex':0,'delta':'thinking'}`).
			item("item/completed", childA, "ta1", `{'type':'reasoning','id':'r1','summary':['thinking'],'content':[]}`).
			spawn(mainThread, "t1", childB, "call-b").
			turnStarted(childB, "tb1").
			command(childB, "tb1", "c1", "p1", "sleep 100").
			turnCompleted(childB, "tb1", "completed").
			send("turn/interrupt").reply(`{}`).
			turnCompleted(mainThread, "t1", "interrupted").
			send("turn/interrupt").reply(`{}`).
			turnCompleted(childA, "ta1", "interrupted").
			send("thread/backgroundTerminals/terminate").reply(`{'terminated':true}`).
			commandDone(childB, "tb1", "c1", "p1", "failed", -1)
		s.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-main","thr-a","thr-b"],"nextCursor":null}`)
		s.answers["thread/read "+childA] = json.RawMessage(`{"thread":{"id":"thr-a","status":{"type":"active"}}}`)
		s.answers["thread/backgroundTerminals/list "+childB] = json.RawMessage(`{"data":[{"itemId":"c1","processId":"p1","command":"sleep 100"}],"nextCursor":null}`)
	case adaptertest.ScenarioIdleChild:
		// Child A's run completes and the parent reports the run's
		// completion, as the real harness does; Codex keeps the child
		// loaded for more input.
		s.started().
			spawn(mainThread, "t1", childA, "call-a").
			turnStarted(childA, "ta1").
			turnCompleted(childA, "ta1", "completed").
			notify("thread/status/changed", `{'threadId':'thr-a','status':{'type':'idle'}}`).
			item("item/completed", mainThread, "t1", `{'type':'subAgentActivity','id':'subagent-completed-ta1','kind':'completed','agentThreadId':'thr-a','agentPath':'/root/thr-a','model':null}`).
			agentReply("delegated").
			turnCompleted(mainThread, "t1", "completed")
		s.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-main","thr-a"],"nextCursor":null}`)
	case adaptertest.ScenarioStopIgnored:
		s.started()
		s.hang = &fakeharness.Hang{Lines: 3, OnInterrupt: fakeharness.OnInterruptIgnore}
		again()
	case adaptertest.ScenarioReopen:
		s.send("turn/start").reply(`{'turn':{'id':'t1','items':[],'status':'inProgress'}}`).
			turnStarted(adaptertest.SessionID, "t1").
			item("item/completed", adaptertest.SessionID, "t1", `{'type':'agentMessage','id':'msg-1','text':'again','phase':'final_answer'}`).
			turnCompleted(adaptertest.SessionID, "t1", "completed")
		writeRollout(t, l.Home, adaptertest.SessionID)
	case adaptertest.ScenarioResumeLost:
	case adaptertest.ScenarioOpenFails:
		s.send("thread/resume").reply(threadReply(adaptertest.SessionID)).
			turnStarted(adaptertest.SessionID, "t1").
			command(adaptertest.SessionID, "t1", "c1", "p1", "sleep 100")
		s.crash = &fakeharness.Crash{Lines: 3, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
		writeRollout(t, l.Home, adaptertest.SessionID)
	case adaptertest.ScenarioUntypedError:
		s.started().
			notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':false,'error':{'message':'`+adaptertest.UntypedError+`','codexErrorInfo':null}}`).
			notify("turn/completed", `{'threadId':'thr-main','turn':{'id':'t1','items':[],'status':'failed','error':{'message':'`+adaptertest.UntypedError+`','codexErrorInfo':null}}}`)
	case adaptertest.ScenarioExitMidTurn:
		s.started().
			item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'msg-1','text':'','phase':null}`)
		s.crash = &fakeharness.Crash{Lines: 4, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
		again()
	case adaptertest.ScenarioExitAfterAccept:
		s.send("thread/start").reply(threadReply(mainThread)).
			send("turn/start").reply(`{'turn':{'id':'t1','items':[],'status':'inProgress'}}`)
		s.crash = &fakeharness.Crash{Lines: 2, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
		again()
	case adaptertest.ScenarioFailedQuietly:
		s.started().
			notify("turn/completed", `{'threadId':'thr-main','turn':{'id':'t1','items':[],'status':'failed','error':{'message':'`+adaptertest.QuietError+`','codexErrorInfo':null},'durationMs':120}}`)
	case adaptertest.ScenarioConfig:
		l = testModel(l)
	case adaptertest.ScenarioCommands:
	case adaptertest.ScenarioQuestion:
		s.started().
			askUser().
			answered().
			notify("serverRequest/resolved", `{'threadId':'thr-main','requestId':'srv-1'}`).
			agentReply("thanks").
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioQuestionStop:
		s.started().
			askUser().
			send("turn/interrupt").reply(`{}`).
			notify("serverRequest/resolved", `{'threadId':'thr-main','requestId':'srv-1'}`).
			turnCompleted(mainThread, "t1", "interrupted")
	case adaptertest.ScenarioPlan:
		s.started().
			notify("turn/plan/updated", `{'threadId':'thr-main','turnId':'t1','explanation':null,'plan':[{'step':'Read the code','status':'inProgress'}]}`).
			notify("turn/plan/updated", `{'threadId':'thr-main','turnId':'t1','explanation':'next','plan':[{'step':'Read the code','status':'completed'},{'step':'Write the fix','status':'inProgress'}]}`).
			agentReply("planned").
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioCompact:
		s.compactStarted().
			item("item/started", mainThread, "t1", `{'type':'contextCompaction','id':'cc1'}`).
			notify("thread/tokenUsage/updated", `{'threadId':'thr-main','turnId':'t1','tokenUsage':{'total':{'totalTokens':7146,'inputTokens':7000,'cachedInputTokens':0,'outputTokens':146,'reasoningOutputTokens':0},'last':{'totalTokens':7146,'inputTokens':0,'cachedInputTokens':0,'outputTokens':0,'reasoningOutputTokens':0},'modelContextWindow':258400}}`).
			item("item/completed", mainThread, "t1", `{'type':'contextCompaction','id':'cc1'}`).
			turnCompleted(mainThread, "t1", "completed")
	case adaptertest.ScenarioCompactEmpty:
		s.compactStarted().
			turnCompleted(mainThread, "t1", "failed")
	case adaptertest.ScenarioCompactStop:
		s.compactStarted().
			item("item/started", mainThread, "t1", `{'type':'contextCompaction','id':'cc1'}`).
			send("turn/interrupt").reply(`{}`).
			turnCompleted(mainThread, "t1", "interrupted")
	default:
		t.Fatalf("no script for scenario %s", sc)
	}
	s.use(t, more...)
	return l
}

func (s *script) compactStarted() *script {
	return s.send("thread/start").reply(threadReply(mainThread)).
		send("thread/compact/start").reply(`{}`).
		turnStarted(mainThread, "t1")
}
