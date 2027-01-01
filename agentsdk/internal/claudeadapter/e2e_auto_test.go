// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// checked has Claude Code reach the model API through the test. of says, for a tool call, what the request told auto's
// check of the rules in whose answer the call came, and that answer, which has the check's verdict.
func checked(t *testing.T, base, key string) (address string, of func(call string) (rules, answer string)) {
	var mu sync.Mutex
	var asked, answers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		out, _ := http.NewRequestWithContext(r.Context(), r.Method, base+r.URL.RequestURI(), bytes.NewReader(body))
		out.Header = r.Header.Clone()
		out.Header.Del("Authorization")
		out.Header.Del("Accept-Encoding")
		out.Header.Set("X-Api-Key", key)
		got, err := http.DefaultClient.Do(out)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer got.Body.Close()
		answer, _ := io.ReadAll(got.Body)
		var asks struct{ Safeguards json.RawMessage }
		_ = json.Unmarshal(body, &asks)
		mu.Lock()
		asked, answers = append(asked, string(asks.Safeguards)), append(answers, string(answer))
		mu.Unlock()
		w.Header().Set("Content-Type", got.Header.Get("Content-Type"))
		w.WriteHeader(got.StatusCode)
		w.Write(answer)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(call string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		i := slices.IndexFunc(answers, func(a string) bool { return strings.Contains(a, call) })
		return asked[i], answers[i]
	}
}

// TestE2ERuleTakenBackUnderAuto takes a rule back while a subagent runs in auto. Its next call, and one of the next
// process, go to the check without the rule.
func TestE2ERuleTakenBackUnderAuto(t *testing.T) {
	requireE2E(t)
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	testenv.ClaudeEnv(t)
	address, of := checked(t, cmp.Or(os.Getenv("ANTHROPIC_BASE_URL"), "https://api.anthropic.com"), os.Getenv("ANTHROPIC_API_KEY"))
	t.Setenv("ANTHROPIC_API_KEY", "")
	e := &env{t: t, home: t.TempDir(), work: resolve(t.TempDir())}
	write := func(name, data string) { e.write(filepath.Join(e.work, name), data) }
	write("one.txt", "")
	write("wait", "#!/bin/sh\nuntil [ -e \"$1\" ]; do sleep 1; done\n")
	os.Chmod(filepath.Join(e.work, "wait"), 0o755)
	l := realClaude(t, e.home, e.work)
	l.Model = &adapter.ModelEndpoint{BaseURL: address, Token: "none", Models: models.Models}
	s := sessionOf(t, e, l, adapter.Options{}, &corev1.Config{})
	s.Timeout = e2eTurnTimeout
	config := func(mode, allow string) *corev1.Config {
		return &corev1.Config{Model: ptr("claude-sonnet-5-5"), PermissionMode: ptr(mode), Rules: rules(allow, "")}
	}
	call := func(main bool, command string) string {
		return s.Wait("the call "+command, func(ev adapter.Event) bool {
			c, is := ev.Data.(created)
			return is && (ev.ThreadID == types.MainThreadID) == main && c.Message.GetToolCall().GetRawName() == "Bash" &&
				strings.Contains(string(mustJSON(c.Message.GetToolCall().GetInput().AsInterface())), command)
		}).Data.(created).Message.Id
	}
	runs := func(id string, rule bool) {
		t.Helper()
		result := s.Wait("the result of "+id, func(ev adapter.Event) bool {
			c, is := ev.Data.(created)
			return is && c.Message.GetToolResult() != nil && c.Message.GetReplyTo().GetMessageId() == id
		}).Data.(created).Message.GetToolResult()
		told, answer := of(id)
		if result.GetIsError() || strings.Contains(told, "chmod:") != rule || !strings.Contains(answer, `"evaluated"`) {
			t.Errorf("with the rule %v: the result is %v, the request says %s, the answer is %s", rule, result, told, answer)
		}
	}

	s.open(config("bypass", ""))
	s.turn("m1", `Use the Agent tool once, with run_in_background set to true and subagent_type general-purpose. Give it exactly this prompt:

Do these four steps with the Bash tool, one call for each, in this order. Do not stop when a step fails, and do not try another way.
Step 1: ./wait a.txt
Step 2: chmod 640 one.txt
Step 3: ./wait b.txt
Step 4: chmod 600 one.txt
Then reply with what each step said.

Then end your turn at once, without waiting for the subagent. Reply with only the word: started.`)
	call(false, "./wait a.txt")
	s.set(config("auto", "Bash(./wait:*) Bash(chmod:*)"))
	write("a.txt", "")
	runs(call(false, "chmod 640"), true)
	call(false, "./wait b.txt")
	s.set(config("auto", "Bash(./wait:*)"))
	write("b.txt", "")
	runs(call(false, "chmod 600"), false)
	s.Next("the end of the turn that begins with the subagent's end", mainTurnEnded)
	if _, err := s.Reopen(); err != nil {
		t.Fatal(err)
	}
	s.turn("m2", "Run this command with the Bash tool, once: chmod 644 one.txt\nDo not try another way. Then reply with only the word: done.")
	runs(call(true, "chmod 644"), false)
}
