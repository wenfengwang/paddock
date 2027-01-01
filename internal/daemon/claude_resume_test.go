// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestClaudeResumeCLI(t *testing.T) {
	mode := os.Getenv("PADDOCK_TEST_RESUME_CLI")
	if mode == "" {
		t.Skip("subprocess only")
	}
	if !slices.Contains(os.Args, "--resume") {
		t.Fatal("expected --resume")
	}
	in := json.NewDecoder(os.Stdin)
	var read bool
	_, err := os.Stat("reject")
	reject := err == nil
	const empty = `{"type":"result","session_id":"conversation","subtype":"success","is_error":false,"num_turns":0,"duration_api_ms":0,"result":"","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"origin":{"kind":"task-notification"}}`
	for {
		var line struct {
			UUID      string `json:"uuid"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if in.Decode(&line) != nil {
			return
		}
		switch line.Request.Subtype {
		case "initialize":
			fmt.Println(`{"type":"system","subtype":"task_notification","task_id":"old","status":"failed","reason":"unfinished_at_resume","uuid":"n","session_id":"conversation"}`)
		case "get_settings":
			if !read {
				read = true
				fmt.Println(`{"type":"system","subtype":"init","model":"test","session_id":"conversation"}`)
				if mode == "live" {
					fmt.Println(empty)
					fmt.Println(`{"type":"system","subtype":"task_started","task_id":"live","task_type":"local_bash","is_backgrounded":true}`)
					fmt.Println(`{"type":"system","subtype":"task_notification","task_id":"live","status":"completed","run_id":"r","uuid":"done","session_id":"conversation"}`)
					fmt.Println(`{"type":"system","subtype":"init","session_id":"conversation"}`)
					fmt.Println(`{"type":"system","subtype":"status","status":"requesting"}`)
				}
			}
			if mode == "effort" || mode == "compact" {
				fmt.Printf(`{"type":"control_response","response":{"request_id":%q,"subtype":"success","response":{"applied":{"model":"test","effort":"high"}}}}`+"\n", line.RequestID)
				continue
			}
			if reject {
				fmt.Printf(`{"type":"control_response","response":{"request_id":%q,"subtype":"error","error":"model read failed"}}`+"\n", line.RequestID)
				continue
			}
			if _, err := os.Stat("reject"); err == nil {
				os.Exit(1)
			}
		case "":
			if line.UUID == "" {
				continue
			}
			f, err := os.OpenFile("inputs", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(f, line.UUID)
			f.Close()
			fmt.Printf(`{"type":"command_lifecycle","command_uuid":%q,"state":"queued"}`+"\n", line.UUID)
			if mode != "live" {
				fmt.Println(empty)
			}
			fmt.Printf(`{"type":"command_lifecycle","command_uuid":%q,"state":"started"}`+"\n", line.UUID)
			fmt.Printf(`{"type":"system","subtype":"init","session_id":"conversation","user_message_uuids":[%q]}`+"\n", line.UUID)
			if mode != "crash" {
				fmt.Printf(`{"type":"result","subtype":"success","result":"ok","user_message_uuid":%q}`+"\n", line.UUID)
			}
			continue
		}
		fmt.Printf(`{"type":"control_response","response":{"request_id":%q,"subtype":"success","response":{"applied":{"model":"test"},"models":[{"value":"test","supportsEffort":true,"supportedEffortLevels":["high","xhigh"]}]}}}`+"\n", line.RequestID)
	}
}

func TestClaudeResumeDuringModelCheck(t *testing.T) {
	for _, mode := range []string{"cold", "restart", "live", "crash", "effort", "compact"} {
		t.Run(mode, func(t *testing.T) {
			isolate(t)
			bin := t.TempDir()
			script := `#!/bin/sh
if [ "$1" != --print ]; then printf '[]\n'; exit; fi
exec "$PADDOCK_TEST_CLI_BIN" -test.run '^TestClaudeResumeCLI$' -- "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("PADDOCK_TEST_CLI_BIN", os.Args[0])
			t.Setenv("PADDOCK_TEST_RESUME_CLI", mode)
			e := newEnvOnly(t, fakeadapter.AllCaps)
			e.workspace = t.TempDir()
			project := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(e.workspace, "-")
			dir := filepath.Join(e.homeRoot, "ses_1", "projects", project)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "conversation.jsonl"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			opened := make(chan adapter.Adapter, 2)
			e.opener = func(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
				if o.Probe {
					return e.op.Open(ctx, h, l, o, now, last)
				}
				a, refused, err := harnesses.Open(ctx, h, l, o, now, last)
				opened <- a
				return a, refused, err
			}
			cfg := &corev1.Config{Model: proto.String("test")}
			if mode == "effort" || mode == "compact" {
				cfg.Effort = proto.String("xhigh")
			}
			e.gw.SetConfig(cfg)
			e.gw.OpenHarnessSession("ses_1", string(harnesses.ClaudeCode), "")
			e.gw.SetHarnessSessionID("ses_1", "conversation")
			e.boot(linkv1.Start_START_RESTART)
			var want []string
			if mode == "restart" {
				want = append(want, e.gw.UserText("ses_1", "prime"))
				e.gw.Wait(func() bool {
					return findEvent(e, "session.turn.ended", "main").GetData().GetSessionTurnEnded().GetOutcome() == "completed"
				})
				e.gw.Wait(func() bool { return len(e.gw.LiveReports()) != 0 })
			}
			if mode != "crash" && mode != "live" {
				if err := os.WriteFile(filepath.Join(e.workspace, "reject"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "restart" {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if _, err := (<-opened).Facts(ctx); err == nil || ctx.Err() != nil {
					t.Fatalf("first CLI did not exit: %v", err)
				}
			}
			var id string
			if mode == "compact" {
				id = e.gw.UserCompact("ses_1")
			} else {
				id = e.gw.UserText("ses_1", "continue")
			}
			e.gw.WaitLog("ses_1", "message.accepted main "+id)
			e.settle()
			acc := acceptedOf(e, id)
			start := findEvent(e, "session.turn.started", "main")
			data := start.GetData().GetSessionTurnStarted()
			if acc.GetTurnId() != start.GetTurnId() || data.Continues != nil {
				t.Fatalf("start %v, accepted %v", start, acc)
			}
			fact := findEvent(e, "session.harness.emitted", "main")
			if fact == nil || fact.TurnId != nil || fact.GetData().GetSessionHarnessEmitted().GetRawType() != "system/task_notification" {
				t.Fatalf("resume fact %v", fact)
			}
			switch mode {
			case "effort", "compact":
				end := findEvent(e, "session.turn.ended", "main")
				if end.GetTurnId() != acc.GetTurnId() || !strings.Contains(startError(t, e, end, "harness_failed"), "xhigh") || e.gw.LastApplied("ses_1").GetEffort() != "" {
					t.Fatal("stale effort got through resume")
				}
			case "cold", "restart":
				end := findEvent(e, "session.turn.ended", "main")
				if end.GetTurnId() != acc.GetTurnId() || end.GetData().GetSessionTurnEnded().GetReason() != "harness_failed" {
					t.Fatalf("preflight was bypassed: %v", e.sessionLog("ses_1"))
				}
			case "live":
				if data.GetOrigin() != "harness" || len(data.Triggers) != 1 || data.Triggers[0].Id != "live" {
					t.Fatalf("lost real task trigger: %v", start)
				}
				want = append(want, id)
			case "crash":
				if data.GetOrigin() != "user" || start.GetActor().GetKind() != "user" || start.GetCause() != acc.GetCause() || len(data.Triggers) != 0 || findEvent(e, "session.run.ended", "main") != nil {
					t.Fatalf("wrong user turn: %v", e.sessionLog("ses_1"))
				}
				e.boot(linkv1.Start_START_CRASH)
				e.gw.WaitLog("ses_1", "session.turn.started main origin=system continues")
				cont := findEvent(e, "session.turn.started", "main")
				ns := notices(e, "ses_1")
				if len(ns) != 1 || cont.GetData().GetSessionTurnStarted().GetContinues() != acc.GetTurnId() || cont.GetCause() != ns[0].GetId() {
					t.Fatalf("continuation %v, notices %v", cont, ns)
				}
				msg := ns[0].GetData().GetMessageQueued().GetMessage().GetId()
				if acceptedOf(e, msg).GetTurnId() != cont.GetTurnId() {
					t.Fatal("continuation never took the notice")
				}
				want = append(want, id, msg)
				e.boot(linkv1.Start_START_CRASH)
				if len(notices(e, "ses_1")) != 1 {
					t.Fatal("continued the same interruption twice")
				}
			}
			e.stop()
			b, err := os.ReadFile(filepath.Join(e.workspace, "inputs"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := strings.Fields(string(b)); !slices.Equal(got, want) {
				t.Errorf("CLI input IDs %v, want %v", got, want)
			}
		})
	}
}
