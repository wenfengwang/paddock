// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

const rmForbidden = "prefix_rule(\n    pattern=[\"rm\"],\n    decision=\"forbidden\",\n)\n"

func TestRulesReadBackAsSet(t *testing.T) {
	newScript().use(t, newScript())
	a := open(t, testLaunch(t))
	want := &corev1.Rules{
		Allow: []string{`prefix_rule(pattern=["ls"])`, `prefix_rule(pattern=["cat"], decision="allow")`},
		Deny:  []string{rmForbidden, `prefix_rule(pattern=["git", "push"], decision="forbidden")`},
	}
	if err := a.SetRules(want.Allow, want.Deny); err != nil {
		t.Fatal(err)
	}
	if got := a.Live().Rules; !proto.Equal(got, want) {
		t.Errorf("the rules are %v, want %v", got, want)
	}
	if err := a.SetRules(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := a.Live().Rules; !proto.Equal(got, &corev1.Rules{}) {
		t.Errorf("the rules after taking them out are %v", got)
	}
}

// breakRules has the check of a rules file fail from now on.
func breakRules(t *testing.T, file, stderr string) {
	t.Helper()
	path := os.Getenv(fakeharness.EnvScript)
	var s fakeharness.Script
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	s.RuleFaults = map[string]string{file: stderr}
	if data, _ = json.Marshal(s); err == nil {
		err = os.WriteFile(path, data, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestRefusedRulesChangeNothing(t *testing.T) {
	const parse = `failed to parse policy at {path}

Caused by:
    starlark error: error: Parse error: unexpected identifier 'push', expected symbol ')'
     --> {path}:2:10
      |
    2 | Bash(git push --force:*)
      |          ^^^^
      |`
	for _, file := range []string{"allow.rules", "deny.rules", "paddock.rules"} {
		t.Run(file, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			state := newScript().use(t)
			a := open(t, testLaunch(t))
			before := &corev1.Rules{Allow: []string{`prefix_rule(pattern=["ls"])`}}
			if err := a.SetRules(before.Allow, nil); err != nil {
				t.Fatal(err)
			}
			breakRules(t, file, "WARNING: proceeding, even though we could not create PATH aliases: No such file or directory (os error 2)\nError: "+parse)
			err := a.SetRules(nil, []string{rmForbidden, "Bash(git push --force:*)"})
			want := "Codex cannot take the rules. A rule of Codex looks like `prefix_rule(pattern=[\"git\", \"push\"], decision=\"forbidden\")`. Codex says: " +
				strings.ReplaceAll(parse, "{path}", file)
			if err == nil || err.Error() != want {
				t.Errorf("SetRules =\n%v\nwant\n%s", err, want)
			}
			if got := a.Live().Rules; !proto.Equal(got, before) {
				t.Errorf("the rules are %v; want those of before, %v", got, before)
			}
			a.runs()
			if n := state.Invocations(t); n != 1 {
				t.Errorf("Codex started %d times; a refused change asks for no new process", n)
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("the check left %v, %v", left, err)
			}
		})
	}
}

// A check can fail by chance, with the same settings before and after.
func TestRulesAreCheckedAgainUntilTheyAreTaken(t *testing.T) {
	for name, running := range map[string]bool{"at the start": false, "while Codex runs": true} {
		t.Run(name, func(t *testing.T) {
			state := newScript().use(t, newScript())
			a := open(t, testLaunch(t))
			if running {
				a.runs()
			}
			want := &corev1.Rules{Deny: []string{rmForbidden}}
			breakRules(t, "paddock.rules", "")
			a.Now = &corev1.Config{Rules: want}
			for range 2 {
				if refused := a.runs(); refused["rules"] == nil || state.Invocations(t) != 1 {
					t.Fatalf("Codex refuses %v and started %d times, want the rules refused and no new process", refused, state.Invocations(t))
				}
			}
			breakRules(t, "", "")
			if refused := a.runs(); len(refused) != 0 || state.Invocations(t) != 2 {
				t.Errorf("Codex refuses %v and started %d times, want nothing refused and one new process", refused, state.Invocations(t))
			}
			if got := a.Live().Rules; !proto.Equal(got, want) {
				t.Errorf("the rules are %v, want %v", got, want)
			}
		})
	}
}

func TestRulesCheckEndsAtItsTimeLimit(t *testing.T) {
	limit := rulesTimeout
	rulesTimeout = 5 * time.Second
	t.Cleanup(func() { rulesTimeout = limit })
	newScript().use(t)
	child := fakeharness.State{Dir: t.TempDir()}
	l := testLaunch(t)
	l.Testing.Command = filepath.Join(child.Dir, "codex")
	slow := "#!/bin/sh\n[ \"$1\" = execpolicy ] || exec " + filepath.Join(fakeBin, "codex") + " \"$@\"\n/bin/sleep 300 &\necho $! >> " + child.Dir + "/pids\nwait\n"
	if err := os.WriteFile(l.Testing.Command, []byte(slow), 0o755); err != nil {
		t.Fatal(err)
	}
	a := open(t, l)
	err := a.SetRules(nil, []string{rmForbidden})
	if want := "check rules: codex execpolicy check: context deadline exceeded: no output"; err == nil || err.Error() != want {
		t.Errorf("SetRules = %v, want %s", err, want)
	}
	if got := a.Live().Rules; !proto.Equal(got, &corev1.Rules{}) {
		t.Errorf("the rules are %v, want none", got)
	}
	if n := len(child.PIDs(t)); n != 1 {
		t.Fatalf("the rules were checked %d times, want once", n)
	}
	for deadline := time.Now().Add(time.Minute); len(child.LivePIDs(t)) > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the check left a process it had started")
		}
	}
}

func TestE2ERules(t *testing.T) {
	if os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_E2E=1 to run against the pinned Codex CLI; needs no login and no model")
	}
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	a := open(t, adaptercore.Launch{Launch: adapter.Launch{WorkDir: t.TempDir(), Home: t.TempDir()},
		Testing: adaptercore.Testing{Command: filepath.Join(testenv.ToolsBin(t), "codex")}})
	taken := &corev1.Rules{
		Allow: []string{`prefix_rule(pattern=["ls"])`, `prefix_rule(["git", ["status", "diff"]], "allow", match=["git diff"])`},
		Deny: []string{rmForbidden, `[prefix_rule(pattern=[c], decision="forbidden") for c in ["dd", "mkfs"]]`,
			`network_rule(host="example.com", protocol="https", decision="deny")`, `host_executable(name="git", paths=["/usr/bin/git"])`},
	}
	if err := a.SetRules(taken.Allow, taken.Deny); err != nil {
		t.Fatal(err)
	}
	const push = `prefix_rule(pattern=["git", "push"]`
	const allow, deny = `a rule under allow has decision="allow"`, `a rule under deny has decision="forbidden"`
	for _, tc := range []struct {
		allow, deny []string
		want        []string
	}{
		{nil, []string{rmForbidden, "Bash(git push --force:*)"}, []string{"deny.rules", "| Bash(git push --force:*)", "Parse error: unexpected identifier 'push', expected symbol ')'"}},
		{nil, []string{"WebSearch"}, []string{"deny.rules", "Variable `WebSearch` not found"}},
		{nil, []string{push + `, decision="forbidden"`, rmForbidden}, []string{"deny.rules:3:1", "Parse error: unexpected identifier 'prefix_rule', expected symbol ')'"}},
		{nil, []string{push + `, decision="deny")`}, []string{push + `, decision="deny")`, deny}},
		{nil, []string{push + `, decision="forbidden", match=["git pull"])`}, []string{"expected every example to match at least one rule"}},
		{nil, []string{push + `)`}, []string{push + ")", deny}},
		{nil, []string{push + `, decision="allow")`}, []string{push + `, decision="allow")`, deny}},
		{nil, []string{`prefix_rule(["git", "push"], "prompt")`}, []string{`prefix_rule(["git", "push"], "prompt")`, deny}},
		{[]string{push + `, decision="prompt")`}, nil, []string{push + `, decision="prompt")`, allow}},
		{[]string{push + `, decision="forbidden")`}, nil, []string{push + `, decision="forbidden")`, allow}},
	} {
		err := a.SetRules(tc.allow, tc.deny)
		if err == nil {
			t.Errorf("%q, %q was taken", tc.allow, tc.deny)
			continue
		}
		t.Log(err)
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q, %q: %v; want it to say %q", tc.allow, tc.deny, err, want)
			}
		}
		if strings.Contains(err.Error(), "WARNING") || strings.Contains(err.Error(), os.TempDir()) {
			t.Errorf("%q, %q: %v; want no warning and no path", tc.allow, tc.deny, err)
		}
		if got := a.Live().Rules; !proto.Equal(got, taken) {
			t.Errorf("the rules after a refusal are %v, want %v", got, taken)
		}
	}
}
