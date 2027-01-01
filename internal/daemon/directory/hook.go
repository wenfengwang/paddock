// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	HookCommand = "git-hook"
	SessionEnv  = "PADDOCK_SESSION_ID"

	receiveHook = "proc-receive"
	answerWait  = 10 * time.Minute
	answerPause = 20 * time.Millisecond
)

func hookScript(bin string) string {
	return "#!/bin/sh\nexec " + quote(bin) + " " + HookCommand + " \"$0\" \"$@\"\n"
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func RunHook(args []string, in io.Reader, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(out, "usage: paddockd "+HookCommand+" HOOK [ARG…]")
		return 2
	}
	h := hookRun{name: filepath.Base(args[0]), args: args[1:], in: in, out: out}
	run := h.committed
	if h.name == receiveHook {
		run = h.receive
	}
	if err := run(); err != nil {
		fmt.Fprintln(out, notLive(err))
		return 1
	}
	return 0
}

func notLive(err error) string { return fmt.Sprintf("Not live: %v. Run git push to try again.", err) }

type hookRun struct {
	name string
	args []string
	in   io.Reader
	out  io.Writer
}

func hookGit(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		err = &gitError{args[0], strings.TrimSpace(string(exit.Stderr))}
	}
	return strings.TrimSpace(string(out)), err
}

func (h hookRun) committed() error {
	gitDir, err := hookGit("rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(gitDir, name))
		return err == nil
	}
	head, _ := hookGit("symbolic-ref", "--quiet", "HEAD")
	switch h.name {
	case "post-commit":
		if exists("rebase-merge") || exists("rebase-apply/rebasing") {
			return nil
		}
		if kind, left := h.sequence(gitDir); left > 0 {
			fmt.Fprintf(h.out, "Not live yet: git %s has %d more to go, and the last one is pushed. To stop here, run git %s --quit, then git push.\n", kind, left, kind)
			return nil
		}
	case "post-merge":
		if len(h.args) > 0 && h.args[0] == "1" {
			return nil
		}
	case "post-applypatch":
		if exists("rebase-apply/rebasing") || readNumber(gitDir, "rebase-apply/next") < readNumber(gitDir, "rebase-apply/last") {
			return nil
		}
	case "post-rewrite":
		if len(h.args) == 0 || h.args[0] != "rebase" {
			return nil
		}
		if head == "" {
			if head = h.rebased(gitDir); head == "" {
				fmt.Fprintln(h.out, "Not live yet: git does not say which branch it rebased. If it is main, run git push.")
				return nil
			}
		}
	}
	commit, err := hookGit("rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	if head != mainRef {
		h.elsewhere(commit, strings.TrimPrefix(head, "refs/heads/"))
		return nil
	}
	old, _ := hookGit("rev-parse", "--verify", "--quiet", originRef)
	if commit != old {
		_, err = h.ask(commit, cmp.Or(old, commit))
	}
	return err
}

func (h hookRun) rebased(gitDir string) string {
	if b, err := os.ReadFile(filepath.Join(gitDir, "rebase-apply", "head-name")); err == nil {
		return strings.TrimSpace(string(b))
	}
	rewritten, _ := io.ReadAll(h.in)
	commits := strings.Fields(string(rewritten))
	if len(commits) < 2 {
		return ""
	}
	branches, _ := hookGit("for-each-ref", "--format=%(refname)", "--points-at="+commits[len(commits)-2], "refs/heads")
	if strings.Contains(branches, "\n") {
		return ""
	}
	return branches
}

func (h hookRun) elsewhere(commit, branch string) {
	if branch == "" {
		fmt.Fprintf(h.out, "Not live: %s is on no branch, and Paddock runs main. To put it into effect, git switch main, then git merge %s.\n", short(commit), short(commit))
		return
	}
	fmt.Fprintf(h.out, "Not live: %s is on the branch %s, and Paddock runs main. To put it into effect, git switch main, then git merge %s.\n", short(commit), branch, branch)
}

func (h hookRun) sequence(gitDir string) (string, int) {
	b, err := os.ReadFile(filepath.Join(gitDir, "sequencer", "todo"))
	if err != nil {
		return "", 0
	}
	kind, n := "cherry-pick", 0
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "revert ") {
			kind = "revert"
		}
		n++
	}
	return kind, n - 1
}

func readNumber(gitDir, name string) int {
	b, _ := os.ReadFile(filepath.Join(gitDir, name))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// receive decides a push by hand, which git hands over as git help hooks says under proc-receive.
func (h hookRun) receive() error {
	in := bufio.NewReader(h.in)
	if _, err := readLines(in); err != nil {
		return err
	}
	if err := writeLines("version=1"); err != nil {
		return err
	}
	updates, err := readLines(in)
	if err != nil {
		return err
	}
	var refs, refused []string
	live, push := false, []string(nil)
	for _, u := range updates {
		f := strings.Fields(u)
		if len(f) != 3 {
			return fmt.Errorf("git handed over %q", u)
		}
		refs = append(refs, f[2])
		switch name := strings.TrimPrefix(strings.TrimPrefix(f[2], "refs/heads/"), "refs/tags/"); {
		case f[2] != mainRef:
			refused = append(refused, name+" is not main, and Paddock runs only main. Merge it into main; it needs no push of its own.")
		case strings.Trim(f[1], "0") == "":
			refused = append(refused, "main cannot be deleted, because Paddock runs it.")
		default:
			push = f
		}
	}
	if len(refused) > 0 {
		fmt.Fprintln(h.out, strings.Join(refusal(refused[0]), "\n"))
	} else if live, err = h.ask(push[1], push[0]); err != nil {
		fmt.Fprintln(h.out, notLive(err))
	}
	for i, ref := range refs {
		if refs[i] = "ok " + ref; !live {
			refs[i] = "ng " + ref + " not live"
		}
	}
	return writeLines(refs...)
}

func readLines(r io.Reader) (lines []string, err error) {
	for {
		var head [4]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return nil, err
		}
		n, err := strconv.ParseUint(string(head[:]), 16, 16)
		if err != nil || n == 0 {
			return lines, err
		}
		line := make([]byte, max(n, 4)-4)
		if _, err := io.ReadFull(r, line); err != nil {
			return nil, err
		}
		lines = append(lines, string(line))
	}
}

func writeLines(lines ...string) error {
	text := ""
	for _, l := range lines {
		text += fmt.Sprintf("%04x%s", len(l)+4, l)
	}
	_, err := os.Stdout.WriteString(text + "0000")
	return err
}

// ask has paddockd decide a push. They write each other files in the repository, because a harness can keep a command
// from the network and from sockets.
func (h hookRun) ask(commit, old string) (live bool, err error) {
	gitDir, err := hookGit("rev-parse", "--git-common-dir")
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(request{Commit: commit, Old: old, SessionID: os.Getenv(SessionEnv)})
	if err != nil {
		return false, err
	}
	name := filepath.Join(gitDir, pushesDir, fmt.Sprintf("%020d-%d", time.Now().UnixNano(), os.Getpid()))
	defer func() { os.Remove(name + requestFile); os.Remove(name + answerFile) }()
	if err := replaceFile(name+requestFile, string(b), 0o644); err != nil {
		return false, err
	}
	for end := time.Now().Add(answerWait); time.Now().Before(end); time.Sleep(answerPause) {
		b, err := os.ReadFile(name + answerFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		h.out.Write(b)
		if live = strings.HasPrefix(string(b), isLive); live {
			// paddockd has moved both already, unless the version is late
			if _, err := hookGit("update-ref", originRef, commit, old); err == nil {
				hookGit("update-ref", trackingRef, commit)
			}
		}
		return live, err
	}
	return false, errors.New("paddockd does not answer")
}
