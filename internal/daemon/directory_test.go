// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func init() {
	if len(os.Args) > 1 && os.Args[1] == directory.HookCommand {
		os.Exit(directory.RunHook(os.Args[2:], os.Stdin, os.Stderr))
	}
}

func (e *runEnv) git(args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = e.paths.PaddockHome()
	cmd.Env = append(os.Environ(), "HOME="+e.paths.UserHome(), directory.SessionEnv+"=ses_1")
	e.user.Cmd(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (e *runEnv) waitFile(name, want string) {
	e.t.Helper()
	var got []byte
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got, _ = os.ReadFile(filepath.Join(e.paths.PaddockHome(), name)); string(got) == want {
			return
		}
	}
	e.t.Fatalf("%s reads %q, want %q", name, got, want)
}

func newDirectoryEnv(t *testing.T) *runEnv {
	e := newRunEnv(t)
	e.gw.SetDirectory(map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n"})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.waitFile("AGENTS.md", "Be brief.\n")
	e.waitFile(agentdir.ReadmeName, agentdir.Readme)
	return e
}

func TestRunKeepsTheAgentsDirectory(t *testing.T) {
	e := newDirectoryEnv(t)
	if err := os.WriteFile(filepath.Join(e.paths.PaddockHome(), "AGENTS.md"), []byte("Be kind.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := e.git("commit", "-qam", "Be kind")
	id := strings.TrimSpace(e.git("rev-parse", "HEAD"))
	if out != "Live: "+id[:7]+"\n" || e.gw.LiveCommit() != id {
		t.Errorf("git commit printed %q; live is %s, the commit is %s", out, e.gw.LiveCommit(), id)
	}
	if p := e.gw.Pushes(); len(p) != 1 || p[0].GetSessionId() != "ses_1" {
		t.Errorf("pushes %v", p)
	}
	e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Be kind and brief.\n"})
	e.waitFile("AGENTS.md", "Be kind and brief.\n")
}

func TestEverySessionMayCommit(t *testing.T) {
	e := newDirectoryEnv(t)
	home := e.paths.PaddockHome()
	want := []string{home, filepath.Join(home, ".git")}
	for id, harness := range map[string]string{"ses_1": "claude-code", "ses_2": "codex", "ses_3": "pi"} {
		e.gw.OpenHarnessSession(id, harness, "")
		e.gw.UserText(id, "hello")
	}
	e.gw.Wait(func() bool { return len(e.launches()) == 3 })
	for _, l := range e.launches() {
		if !slices.Equal(l.WritableDirs, want) {
			t.Errorf("%s: writable directories %q, want %q", filepath.Base(l.Home), l.WritableDirs, want)
		}
	}
}

func TestTheDirectoryIsPutBackAfterATurn(t *testing.T) {
	e := newDirectoryEnv(t)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	time.Sleep(500 * time.Millisecond)
	hook := filepath.Join(".git", "hooks", "post-commit")
	script, err := os.ReadFile(filepath.Join(e.paths.PaddockHome(), hook))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-c", "cd '"+e.paths.PaddockHome()+"' && rm -rf .git README.md").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.waitFile(hook, string(script))
	e.waitFile(agentdir.ReadmeName, agentdir.Readme)
}

func TestAnAgentAnswersThoughPaddockdsOwnRepositoryIsDamaged(t *testing.T) {
	e := newDirectoryEnv(t)
	e.gw.OpenSession("ses_1", "")
	for i, damage := range []string{
		": > HEAD", ": > $(ls objects/pack/*.idx)", "truncate -s 99 $(ls objects/pack/*.pack)", ": > last",
	} {
		e.stop()
		cmd := exec.Command("sh", "-c", "cd *.git && chmod -R u+w objects && "+damage)
		cmd.Dir = e.paths.AgentDir()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", damage, err, out)
		}
		e.boot(linkv1.Start_START_REBOOT, "")
		m := e.gw.UserText("ses_1", damage)
		a := e.op.Next(t)
		a.NextCall(t).Return(nil)
		if i == 0 {
			a.Emit(threadStarted("hs_1"))
		}
		a.Emit(turnStarted(types.OriginUser))
		e.gw.WaitLog("ses_1", "message.accepted main "+m)
		a.Emit(turnEnded(types.OutcomeCompleted))
		e.gw.Wait(func() bool { return len(e.logged("session.turn.ended")) == i+1 })
	}
}

func TestTheDevelopersCommitIsLoadedInTheSandbox(t *testing.T) {
	e := newDirectoryEnv(t)
	commit, r := e.gw.CheckCommit("The developer's", map[string]string{"inbox/github.ts": "export default () => {}\n"}, time.Minute)
	if r.GetResult().GetLoadedEntries() == nil || r.GetResult().GetLoadedEntries().GetError() != "" {
		t.Fatalf("checking %s: %v", commit, r)
	}
	if left, err := filepath.Glob(filepath.Join(e.paths.AgentDir(), "incoming-*")); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v %v", left, err)
	}
	if _, err := os.Stat(filepath.Join(e.paths.PaddockHome(), "inbox")); !os.IsNotExist(err) {
		t.Errorf("a commit that was only checked reached the working copy: %v", err)
	}
}
