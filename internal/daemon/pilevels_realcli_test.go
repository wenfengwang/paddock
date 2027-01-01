// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// sentEffort is the effort a request asks for, in the shape of either protocol: "" when it names none.
func sentEffort(t *testing.T, body string) string {
	t.Helper()
	type config struct {
		Effort string `json:"effort"`
	}
	var req struct {
		Reasoning    config `json:"reasoning"`
		OutputConfig config `json:"output_config"`
		Thinking     struct {
			Type string `json:"type"`
		} `json:"thinking"`
		Messages []struct {
			OutputConfig config `json:"output_config"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	if req.Thinking.Type == "disabled" {
		return "disabled"
	}
	sent := req.Reasoning.Effort + req.OutputConfig.Effort
	for _, m := range req.Messages {
		if m.OutputConfig.Effort != "" {
			sent = m.OutputConfig.Effort
		}
	}
	return sent
}

// Pi keeps the thinking level "off" in a conversation that ran on a model without effort levels. On a model with levels,
// the same one with newer metadata or another one, the conversation goes on at the lowest level, as Pi clamps "off". A
// new conversation starts at Pi's own default.
func TestPiLeavesTheLevelOffRealCLI(t *testing.T) {
	isolateHarnesses(t)
	levels := []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh}
	for _, protocol := range []string{"openai", "anthropic"} {
		for _, how := range []string{"opened again", "switched"} {
			t.Run(protocol+" "+how, func(t *testing.T) {
				stub := newFakeModel(t)
				work, home := t.TempDir(), t.TempDir()
				endpoint := &adapter.ModelEndpoint{BaseURL: stub.srv.URL, Token: "token", Models: map[string]adapter.ModelInfo{
					"plain": {Protocol: protocol, ContextWindow: 200_000}, "levels": {Protocol: protocol, ContextWindow: 200_000, Efforts: levels}}}
				var changed []*corev1.HarnessSections
				var conversation *string
				open := func(model string) *realHarness {
					return openReal(t, harnesses.Pi, harnesses.Launch{WorkDir: work, Home: home, Model: endpoint}, conversation, &corev1.Config{Model: &model})
				}
				turn := func(a *realHarness) (sent string, reported types.Effort) {
					for _, ev := range a.turn(t, "Go on.") {
						switch data := ev.Data.(type) {
						case *corev1.SessionHarnessChangedData:
							changed = append(changed, data.GetSections())
						case *corev1.SessionThreadStartedData:
							conversation = data.HarnessSessionId
						}
					}
					facts, err := a.Facts(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					calls := stub.seen()
					return sentEffort(t, calls[len(calls)-1].body), types.Effort(facts.GetEffort())
				}

				a := open("plain")
				if sent, reported := turn(a); sent != "" || reported != "" {
					t.Fatalf("without levels the request asks for %q and the adapter reports %q", sent, reported)
				}
				_ = a.Close()
				if how == "switched" {
					a = open("levels")
				} else {
					endpoint.Models["plain"] = endpoint.Models["levels"]
					a = open("plain")
				}
				if sent, reported := turn(a); sent != "low" || reported != types.EffortLow {
					t.Errorf("with levels the request asks for %q and the adapter reports %q, want low", sent, reported)
				}
				if slices.ContainsFunc(changed, func(c *corev1.HarnessSections) bool { return c.Effort != nil }) {
					t.Errorf("no effort was set, and the adapter reports that it changed: %v", changed)
				}

				_ = a.Close()
				conversation = nil
				if sent, reported := turn(open("levels")); sent != "medium" || reported != types.EffortMedium {
					t.Errorf("a new conversation asks for %q and the adapter reports %q, want medium", sent, reported)
				}
			})
		}
	}
}

// OpenAI takes a tool that does not say whether it is strict as strict, and the model then has to make up a timeout for
// every command.
func TestPiSaysWhichToolsAreStrictRealCLI(t *testing.T) {
	isolateHarnesses(t)
	stub, model := newFakeModel(t), "m"
	endpoint := &adapter.ModelEndpoint{BaseURL: stub.srv.URL, Token: "token", Models: map[string]adapter.ModelInfo{model: {Protocol: "openai"}}}
	openReal(t, harnesses.Pi, harnesses.Launch{WorkDir: t.TempDir(), Home: t.TempDir(), Model: endpoint}, nil, &corev1.Config{Model: &model}).turn(t, "Go on.")
	var req struct {
		Tools []struct {
			Name       string
			Strict     *bool
			Parameters struct {
				Required   []string
				Properties map[string]json.RawMessage
			}
		}
	}
	if err := json.Unmarshal([]byte(stub.seen()[0].body), &req); err != nil {
		t.Fatal(err)
	}
	commands := 0
	for _, tool := range req.Tools {
		if tool.Strict == nil {
			t.Errorf("%s does not say whether it is strict", tool.Name)
		}
		if timeout := string(tool.Parameters.Properties["timeout"]); tool.Name == "bash" {
			commands++
			if slices.Contains(tool.Parameters.Required, "timeout") && !strings.Contains(timeout, `"null"`) {
				t.Errorf("a command needs a timeout: %s", timeout)
			}
		}
	}
	if commands != 1 {
		t.Errorf("Pi has %d tools for commands: %v", commands, stub.seen()[0].tools)
	}
}
