// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/linkcut"
)

// slowToLoad is a function's module that takes as long as one with packages, or until ~/on is there while ~/hold is.
const slowToLoad = `import { existsSync, writeFileSync } from "node:fs";
function mark(side) {}
await new Promise((go) => setTimeout(go, 300));
if (existsSync(homedir() + "/hold")) {
  writeFileSync(homedir() + "/here", "");
  while (!existsSync(homedir() + "/on")) await new Promise((go) => setTimeout(go, 20));
}`

// agentsRounds commits once in each round, and then does what git and the hooks say until the commit is live. It edits
// under the lock of the index: git looks at a file a moment before it replaces it, so an edit in that moment is lost when
// paddockd pulls the developer's version, as it is with any git pull.
const agentsRounds = `cd ~/.paddock
for i in $(seq %d %d); do
	touch ~/ready-$i
	until [ -e ~/round-$i ]; do sleep 0.01; done
	until (set -C; : >.git/index.lock) 2>/dev/null; do sleep 0.01; done
	echo "agent $i" | tee -a agent.md >>both.md
	[ $((i %% 2)) = 1 ] || sed -i "1i mark(\"agent $i\");" inbox/work.ts
	[ $((i %% 3)) = 1 ] || sed -i "/^  env:/a \    AGENT_$i: \"yes\"" paddock.yaml
	rm .git/index.lock
	amend=$([ ! -e ~/amend-$i ] || echo --amend)
	next='git add -A && git commit -q $amend -m "agent $i"'
	while true; do
		began=$(date +%%s)
		out=$(eval "$next" 2>&1)
		took=$(($(date +%%s) - began))
		echo "$out"
		[ $took -lt 25 ] || { echo "It took $took seconds."; exit 1; }
		case $out in
		*'Live: '*) break ;;
		*'your copy is behind'*) next='git pull -q' ;;
		*'and your history no longer has it. Run git reset --soft '*', then commit again.'*)
			lost=${out#*'Run git reset --soft '}
			next="git reset --soft ${lost%%%%,*} && git commit -q -m 'agent $i'" ;;
		*'Automatic merge failed; fix conflicts and then commit the result.'*)
			sed -i '/^<<<<<<< /d; /^=======$/d; /^>>>>>>> /d' $(git diff --name-only --diff-filter=U)
			next='git add -A && git commit -q --no-edit' ;;
		*'cannot lock ref'* | *'Another git process seems to be running'*) ;;
		*) exit 1 ;;
		esac
	done
	touch ~/through-$i
done`

// line is what a commit adds to a file. No two commits add the same.
type line struct{ file, text string }

type sides struct {
	*cutAgent
	session   string
	lines     []line
	commits   int
	developer struct {
		lines   []line
		commits int
		behind  int
		both    string // both.md as the developer last left it
	}
}

func (ch *chain) sides(t *testing.T) *sides {
	t.Helper()
	s := &sides{cutAgent: ch.cutAgent(t), commits: 1}
	message, start := "Three texts", "0\n"
	if _, err := ch.c.Agent(s.id).Commits.Create(context.Background(), paddock.CreateCommitRequest{Message: &message,
		Files: map[string]*string{"agent.md": &start, "developer.md": &start, "both.md": &start}}); err != nil {
		t.Fatal(err)
	}
	s.developer.commits, s.developer.both = 1, start
	_, r := s.ask(nil, "hello")
	s.session = r.SessionID
	return s
}

// start has the agent wait for its rounds from first to last, to commit once in each.
func (s *sides) start(first, last int) (through func() string) {
	s.t.Helper()
	r := s.send(&s.session, "run: "+fmt.Sprintf(agentsRounds, first, last))
	s.until("the agent waits for its round", s.exists(s.home(fmt.Sprintf("ready-%d", first))))
	return func() string {
		s.t.Helper()
		out := s.reply(r)
		if strings.Contains(out, "exit status") {
			s.t.Fatalf("the agent gives up:\n%s", out)
		}
		for i := first; i <= last; i++ {
			text := fmt.Sprintf("agent %d", i)
			s.lines = append(s.lines, line{"agent.md", text}, line{"both.md", text})
			if i%2 != 1 {
				s.lines = append(s.lines, line{"inbox/work.ts", fmt.Sprintf("mark(%q);", text)})
			}
			if i%3 != 1 {
				s.lines = append(s.lines, line{"paddock.yaml", fmt.Sprintf(`    AGENT_%d: "yes"`, i)})
			}
			s.commits++
		}
		return out
	}
}

func behind(out string) int { return strings.Count(out, "your copy is behind") }

func (s *sides) begin(round int) error {
	return os.WriteFile(s.home(fmt.Sprintf("round-%d", round)), nil, 0o644)
}

// alone has the agent commit once while the developer does nothing.
func (s *sides) alone(round int) string {
	s.t.Helper()
	through := s.start(round, round)
	if err := s.begin(round); err != nil {
		s.t.Fatal(err)
	}
	return through()
}

// develop commits the developer's line to the live files, and again when they are not live any more. A blind commit
// says no parent, and has both.md as the developer last left it.
func (s *sides) develop(k int, blind bool, files ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	agent, d, text := s.c.Agent(s.id), &s.developer, fmt.Sprintf("developer %d", k)
	message := text
	if blind {
		message += ", blind"
	}
	for {
		latest, err := agent.Commits.ListPage(ctx, paddock.ListOptions{Limit: 1})
		if err != nil {
			return err
		}
		req := paddock.CreateCommitRequest{Message: &message, Files: map[string]*string{}, Parent: &latest.Data[0].ID}
		if blind {
			req.Parent = nil
		}
		var lines []line
		for _, name := range files {
			b, err := agent.Definition.Read(ctx, name)
			if err != nil {
				return err
			}
			l, content := line{name, text}, string(b)
			switch {
			case name == "inbox/work.ts":
				l.text = fmt.Sprintf("mark(%q);", text)
				content = l.text + "\n" + content
			case name == "both.md" && blind:
				content = d.both + l.text + "\n"
			default:
				content += l.text + "\n"
			}
			req.Files[name], lines = &content, append(lines, l)
		}
		_, err = agent.Commits.Create(ctx, req)
		if refused := (*paddock.APIError)(nil); errors.As(err, &refused) && refused.Reason == "behind" {
			d.behind++
			continue
		}
		if err != nil {
			return fmt.Errorf("the developer's commit %d: %w", k, err)
		}
		d.lines, d.both = append(d.lines, lines...), *req.Files["both.md"]
		d.commits++
		return nil
	}
}

// configure changes a field through the config route, which writes paddock.yaml anew.
func (s *sides) configure(k int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := s.c.Agent(s.id).Config.Update(ctx, paddock.ConfigPatch{AskUserTimeout: paddock.Set(int64(k))})
	if err != nil {
		return fmt.Errorf("the developer's change %d of the config: %w", k, err)
	}
	s.developer.lines = append(s.developer.lines, line{"paddock.yaml", fmt.Sprintf("  ask_user_timeout: %d", k)})
	s.developer.commits++
	return nil
}

// whole checks that each line of a commit is in the live version, or that the difference of a later commit shows who
// took it out: only the developer, with a blind commit or a newer value.
func (s *sides) whole() {
	s.t.Helper()
	ctx := context.Background()
	commits := s.cutAgent.commits(s.commits + s.developer.commits)
	for _, r := range s.repositories() {
		for _, ref := range r.refs {
			if got := s.git(r.dir, "rev-parse", ref); got != commits[0] {
				s.t.Errorf("%s in %s is %s, live is %s", ref, r.dir, got, commits[0])
			}
		}
	}
	s.clean(commits)

	added, by := map[line]int{}, map[line][]string{}
	for _, id := range commits {
		c, err := s.c.Agent(s.id).Commits.Get(ctx, id)
		if err != nil {
			s.t.Fatal(err)
		}
		file := ""
		for text := range strings.Lines(c.Diff) {
			text = strings.TrimSuffix(text, "\n")
			if name, ok := strings.CutPrefix(text, "+++ b/"); ok {
				file = name
			} else if after, ok := strings.CutPrefix(text, "+"); ok {
				added[line{file, after}]++
			} else if before, ok := strings.CutPrefix(text, "-"); ok {
				by[line{file, before}] = append(by[line{file, before}], c.Message)
			}
		}
	}
	live := map[line]int{}
	for _, name := range []string{"agent.md", "both.md", "developer.md", "inbox/work.ts", "paddock.yaml"} {
		b, err := s.c.Agent(s.id).Definition.Read(ctx, name)
		if err != nil {
			s.t.Fatal(err)
		}
		for text := range strings.Lines(string(b)) {
			live[line{name, strings.TrimSuffix(text, "\n")}]++
		}
	}
	for _, l := range slices.Concat(s.lines, s.developer.lines) {
		if added[l] == 0 || live[l] != added[l]-len(by[l]) {
			s.t.Errorf("%q in %s is there %d times: added %d times, taken out by %q", l.text, l.file, live[l], added[l], by[l])
		}
		for _, message := range by[l] {
			blind := strings.HasSuffix(message, ", blind") && l.file != "paddock.yaml"
			newer := message == "Change ask_user_timeout" && strings.HasPrefix(l.text, "  ask_user_timeout:")
			if !blind && !newer {
				s.t.Errorf("%q in %s is taken out by %q", l.text, l.file, message)
			}
		}
	}
}

func TestBothSidesAtOnce(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	ch.publish(t, "editions", "", edition(1, slowToLoad, ""))
	commit := func(p linkcut.Place, amends bool) func(t *testing.T) {
		return func(t *testing.T) {
			t.Parallel()
			s := ch.sides(t)
			if amends {
				s.alone(1)
				s.touch(s.home("amend-2"))
			}
			through := s.start(2, 2)
			resume := s.at(p, cut{}, func() {
				if p.Waits != "" {
					s.touch(s.home("hold"))
				}
				if err := s.begin(2); err != nil {
					t.Fatal(err)
				}
			})
			if err := s.develop(1, false, "developer.md", "both.md"); err != nil {
				t.Error(err)
			}
			latest, err := s.c.Agent(s.id).Commits.ListPage(context.Background(), paddock.ListOptions{Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if latest.Data[1].Message == "agent 2" {
				want = 0
			}
			resume()
			if told := behind(through()); told != want {
				t.Errorf("the agent was told %d times that it is behind, want %d", told, want)
			}
			s.alone(3)
			s.whole()
		}
	}
	for _, p := range linkcut.Commit {
		t.Run("the developer commits while "+p.Name, commit(p, false))
		t.Run("the agent amends its live commit, and the developer commits while "+p.Name, commit(p, true))
	}
	// The developer's function waits in its load until the agent's commit is through, for 10 seconds at most. A round in
	// which that is too short says nothing.
	loads := func(t *testing.T, blind bool) (tooShort bool) {
		s := ch.sides(t)
		through := s.start(1, 1)
		s.touch(s.home("hold"))
		done := make(chan error, 1)
		go func() { done <- s.develop(1, blind, "developer.md", "both.md", "inbox/work.ts") }()
		s.until("the developer's function loads", s.exists(s.home("here")))
		if err := s.begin(1); err != nil {
			t.Fatal(err)
		}
		s.until("the agent's commit is through", s.exists(s.home("through-1")))
		s.touch(s.home("on"))
		told, err := behind(through()), <-done
		if refused := (*paddock.APIError)(nil); errors.As(err, &refused) && strings.Contains(refused.Message, "inbox/work.ts did not finish loading in 10 seconds") {
			return true
		}
		if err != nil {
			t.Error(err)
		}
		if told != 0 {
			t.Errorf("the agent was told %d times that it is behind", told)
		}
		if want := map[bool]int{false: 1, true: 0}[blind]; s.developer.behind != want {
			t.Errorf("the developer was told %d times that it is behind, want %d", s.developer.behind, want)
		}
		s.alone(2)
		s.whole()
		return false
	}
	for _, blind := range []bool{false, true} {
		t.Run(fmt.Sprintf("the agent commits while the developer's function loads, blind %v", blind), func(t *testing.T) {
			t.Parallel()
			for n := 1; loads(t, blind); n++ {
				if n == 3 {
					t.Fatal("the agent's commit took longer than a function may load, three times")
				}
			}
		})
	}
	t.Run("both commit without a pause", func(t *testing.T) {
		t.Parallel()
		n, err := strconv.Atoi(cmp.Or(os.Getenv("PADDOCK_TEST_COMMITS"), "8"))
		if err != nil {
			t.Fatal(err)
		}
		s := ch.sides(t)
		done := make(chan error, 1)
		go func() { done <- s.race(n) }()
		told := 0
		for i := 1; i <= n; i += 4 {
			told += behind(s.start(i, min(i+3, n))())
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		s.alone(n + 1)
		s.whole()
		t.Logf("the agent was told %d times that it is behind, the developer %d times", told, s.developer.behind)
	})
}

// race has the developer commit one to three times in each round of the agent's, without a pause.
func (s *sides) race(rounds int) error {
	k := 0
	for i := 1; i <= rounds; i++ {
		if err := s.begin(i); err != nil {
			return err
		}
		for range 1 + i%3 {
			k++
			err := error(nil)
			if k%3 == 0 {
				err = s.configure(k)
			} else {
				err = s.develop(k, k%7 == 0, "developer.md", "both.md", "inbox/work.ts")
			}
			if err != nil {
				return err
			}
		}
		through := s.exists(s.home(fmt.Sprintf("through-%d", i)))
		for deadline := time.Now().Add(90 * time.Second); !through(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				return fmt.Errorf("the agent's commit %d does not get through", i)
			}
		}
	}
	return nil
}
