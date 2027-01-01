// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

type release struct {
	files   map[string]string
	message string
}

func (r release) Files() []agentdir.File {
	var files []agentdir.File
	for _, path := range slices.Sorted(maps.Keys(r.files)) {
		mode := uint32(agentdir.ModeFile)
		if strings.HasSuffix(path, ".sh") {
			mode = agentdir.ModeExecutable
		}
		files = append(files, agentdir.File{Path: path, Mode: mode, Size: int64(len(r.files[path]))})
	}
	return files
}

func (r release) Read(path string) ([]byte, error) { return []byte(r.files[path]), nil }

func (r release) template(version int64) directory.Template {
	return directory.Template{Name: "support-bot", Version: version, Message: r.message, At: noon.Add(time.Duration(version) * time.Hour), Files: r}
}

func (g *gateway) createFrom(agentID string, version int64, r release) *directory.Version {
	g.t.Helper()
	return g.must(g.commit(g.cache, agentID, directory.ByPaddock, func(ctx context.Context, repo *directory.Repo) (*directory.Commit, error) {
		return repo.Template(ctx, r.template(version))
	}))
}

func (g *gateway) offer(agentID string, version int64, r release) string {
	g.t.Helper()
	var id string
	err := g.cache.Do(g.t.Context(), agentID, func(repo *directory.Repo) error {
		c, err := repo.Template(g.t.Context(), r.template(version))
		if err != nil {
			return err
		}
		pack, err := repo.Pack(g.t.Context(), c.ID)
		if err != nil {
			return err
		}
		id, pack.Templates = c.ID, map[int64]string{version: c.ID}
		return pgx.BeginFunc(g.t.Context(), g.db.Pool, func(tx pgx.Tx) error { return directory.AddPack(g.t.Context(), tx, agentID, pack) })
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return id
}

func TestTemplateCommitsAreTheSameForEveryAgent(t *testing.T) {
	g := newGateway(t)
	three := release{files: map[string]string{"paddock.yaml": "name: support-bot\n", "AGENTS.md": "Help.\n", "setup.sh": "true\n"}, message: "The first good one"}
	four := release{files: map[string]string{"paddock.yaml": "name: support-bot\n", "AGENTS.md": "Help them.\n", "setup.sh": "true\n"}}
	one, two := g.createFrom("agt_1", 3, three), g.createFrom("agt_2", 3, three)
	if one.CommitID != two.CommitID {
		t.Errorf("the first commits are %s and %s", one.CommitID, two.CommitID)
	}
	if one.Message != "Template support-bot, version 3\n\nThe first good one" {
		t.Errorf("message = %q", one.Message)
	}
	g.tag("agt_1", 3, one.CommitID)
	g.tag("agt_2", 3, two.CommitID)
	g.develop("agt_2", "Go its own way", map[string]string{"AGENTS.md": "Help.\nBe kind.\n"})

	next, other := g.offer("agt_1", 4, four), g.offer("agt_2", 4, four)
	if next != other {
		t.Errorf("the commits of version 4 are %s and %s", next, other)
	}
	if live := g.live("agt_1"); live.CommitID != one.CommitID {
		t.Errorf("live = %s, want %s: a new version of the template is not taken", live.CommitID, one.CommitID)
	}
	for _, agentID := range []string{"agt_1", "agt_2"} {
		state, err := g.state(agentID)
		if want := map[int64]string{3: one.CommitID, 4: next}; err != nil || !maps.Equal(state.Templates, want) {
			t.Errorf("the template's commits of %s = %v, %v, want %v", agentID, state.Templates, err, want)
		}
	}

	s := g.sandbox("agt_2")
	if got := s.Git("log", "--format=%an <%ae> %at %cn <%ce> %ct|%s", "-1", next); got != "paddock <paddock@paddock> 1799424000 paddock <paddock@paddock> 1799424000|Template support-bot, version 4" {
		t.Errorf("commit = %q", got)
	}
	if got := s.Git("rev-parse", next+"^"); got != one.CommitID {
		t.Errorf("version 4 is on top of %s, want %s", got, one.CommitID)
	}
	if got := s.Git("diff", "--stat", one.CommitID, next); !strings.Contains(got, "AGENTS.md | 2 +-") {
		t.Errorf("what changed = %q", got)
	}
	s.Write("notes.md", "a\n")
	s.Commit("Take notes")
	v, err := s.push()
	if err != nil || v.TemplateVersion != 3 {
		t.Errorf("before the merge the agent has version %d (%v), want 3", v.TemplateVersion, err)
	}
	s.Git("merge", "--quiet", "--no-edit", "--strategy-option=ours", next)
	if v, err = s.push(); err != nil || v.TemplateVersion != 4 {
		t.Errorf("after the merge the agent has version %d (%v), want 4", v.TemplateVersion, err)
	}

	s = g.sandbox("agt_1")
	s.Git("merge", "--quiet", "--ff-only", next)
	if v, err = s.push(); err != nil || v.CommitID != next || v.TemplateVersion != 4 {
		t.Errorf("a fast forward to version 4 = %+v, %v", v, err)
	}
}

func (g *gateway) tag(agentID string, version int64, commit string) {
	g.t.Helper()
	if _, err := g.db.Pool.Exec(g.t.Context(), `WITH tagged AS (UPDATE gw_agent_packs SET templates = $2 WHERE agent_id = $1 AND number = 1)
UPDATE gw_agent_commits SET template_version = $3 WHERE agent_id = $1 AND number = 1`, agentID, fmt.Sprintf(`{"%d": %q}`, version, commit), version); err != nil {
		g.t.Fatal(err)
	}
}

func TestTemplateVersionsOutliveAMerge(t *testing.T) {
	g := newGateway(t)
	v := g.createFrom("agt_1", 1, release{files: map[string]string{"paddock.yaml": "name: support-bot\n"}})
	g.tag("agt_1", 1, v.CommitID)
	want := map[int64]string{1: v.CommitID}
	for n := int64(2); n <= 5; n++ {
		want[n] = g.offer("agt_1", n, release{files: map[string]string{"paddock.yaml": fmt.Sprintf("name: support-bot\nversion: %d\n", n)}})
	}
	for i := len(g.packs("agt_1")); i <= 64; i++ {
		g.develop("agt_1", "Change", map[string]string{"AGENTS.md": fmt.Sprintln(i)})
	}
	if got := fmt.Sprint(g.packs("agt_1")); got != "[64 65]" {
		t.Fatalf("packs = %v", got)
	}
	state, err := g.state("agt_1")
	if err != nil || !maps.Equal(state.Templates, want) {
		t.Errorf("the template's commits = %v, %v, want %v", state.Templates, err, want)
	}
	if got := g.offer("agt_1", 6, release{files: map[string]string{"paddock.yaml": "name: support-bot\nversion: 6\n"}}); g.sandbox("agt_1").Git("rev-parse", got+"^") != want[5] {
		t.Error("version 6 is not on top of version 5")
	}
}

func (g *gateway) revert(agentID, version, previous string) (*directory.Version, error) {
	return g.commit(g.cache, agentID, directory.ByDeveloper, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		tree, err := r.Revert(ctx, version, previous, r.State.LiveCommit)
		if err != nil {
			return nil, err
		}
		return r.Create(ctx, directory.Draft{Tree: tree, Parent: r.State.LiveCommit, Message: "Revert", Author: directory.ByDeveloper, At: noon})
	})
}

func TestRevert(t *testing.T) {
	g := newGateway(t)
	ten := func(line3, line8 string) string { return "1\n2\n" + line3 + "\n4\n5\n6\n7\n" + line8 + "\n9\n10\n" }
	first := g.create("agt_1", map[string]string{"AGENTS.md": ten("3", "8"), "old.md": "old\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", ten("three", "8"))
	s.Write("inbox/github.ts", "one\n")
	s.Commit("Half of it")
	s.Write("inbox/github.ts", "export default () => {}\n")
	s.Git("rm", "--quiet", "old.md")
	s.Commit("Change three files")
	second, err := s.push()
	if err != nil {
		t.Fatal(err)
	}
	third := g.develop("agt_1", "Change the eighth line", map[string]string{"AGENTS.md": ten("three", "eight"), "notes.md": "a\n"})

	v := g.must(g.revert("agt_1", second.CommitID, second.Previous))
	if want := map[string]string{"AGENTS.md": ten("3", "eight"), "old.md": "old\n", "notes.md": "a\n"}; !maps.Equal(g.read(g.cache, "agt_1", ""), want) {
		t.Errorf("after the revert of a push of two commits: %v, want %v", g.read(g.cache, "agt_1", ""), want)
	}
	if v.Previous != third.CommitID || !slices.Equal(v.Files, []string{"AGENTS.md", "inbox/github.ts", "old.md"}) {
		t.Errorf("version = %+v", v)
	}
	again := g.must(g.revert("agt_1", second.CommitID, second.Previous))
	if len(again.Files) != 0 {
		t.Errorf("reverting it again changes %v", again.Files)
	}
	g.must(g.revert("agt_1", v.CommitID, v.Previous))
	if want := map[string]string{"AGENTS.md": ten("three", "eight"), "inbox/github.ts": "export default () => {}\n", "notes.md": "a\n"}; !maps.Equal(g.read(g.cache, "agt_1", ""), want) {
		t.Errorf("after the revert of the revert: %v, want %v", g.read(g.cache, "agt_1", ""), want)
	}

	live := g.develop("agt_1", "Change the third line again", map[string]string{"AGENTS.md": ten("drei", "eight"), "inbox/github.ts": "something else\n"})
	_, err = g.revert("agt_1", second.CommitID, second.Previous)
	var conflict *directory.Conflict
	if !errors.As(err, &conflict) || !slices.Equal(conflict.Files, []string{"AGENTS.md", "inbox/github.ts"}) {
		t.Errorf("a revert of what changed since: err = %v", err)
	}
	if got := g.live("agt_1").CommitID; got != live.CommitID {
		t.Errorf("live = %s, want %s", got, live.CommitID)
	}

	g.create("agt_2", map[string]string{"AGENTS.md": "one\n"})
	only := g.live("agt_2")
	g.develop("agt_2", "Two", map[string]string{"notes.md": "a\n"})
	g.must(g.revert("agt_2", only.CommitID, only.Previous))
	if want := map[string]string{"notes.md": "a\n"}; !maps.Equal(g.read(g.cache, "agt_2", ""), want) {
		t.Errorf("after the revert of the first commit: %v, want %v", g.read(g.cache, "agt_2", ""), want)
	}
	if first.CommitID == only.CommitID {
		t.Error("two agents have the same first commit")
	}
}

func TestEditKeepsWhatItDoesNotName(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("setup.sh", "true\n")
	if err := os.Chmod(filepath.Join(s.Dir, "setup.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("AGENTS.md", filepath.Join(s.Dir, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	s.Write("skills/a/SKILL.md", "a\n")
	s.Write("skills/b", "b\n")
	s.Commit("Add files")
	if _, err := s.push(); err != nil {
		t.Fatal(err)
	}
	g.develop("agt_1", "Edit", map[string]string{
		"setup.sh": "false\n", "empty.md": "", "名前/読む.md": "こんにちは\n", "a \"b\"\t'c'\n.md": "odd\n",
		"skills/a/SKILL.md": deleted, "skills/a": "now a file\n", "skills/b": deleted, "skills/b/SKILL.md": "now a directory\n", "not/there.md": deleted,
	})
	s.Fetch()
	want := []string{"100644 AGENTS.md", "120000 CLAUDE.md", "100644 a \"b\"\t'c'\n.md", "100644 empty.md", "100755 setup.sh", "100644 skills/a", "100644 skills/b/SKILL.md", "100644 名前/読む.md"}
	var got []string
	for record := range strings.SplitSeq(strings.TrimSuffix(s.Input(nil, "ls-tree", "-r", "-z", "origin/main"), "\x00"), "\x00") {
		about, path, _ := strings.Cut(record, "\t")
		got = append(got, about[:6]+" "+path)
	}
	if !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
	files := g.read(g.cache, "agt_1", "")
	if files["setup.sh"] != "false\n" || files["empty.md"] != "" || files["名前/読む.md"] != "こんにちは\n" || files["CLAUDE.md"] != "AGENTS.md" {
		t.Errorf("files = %v", files)
	}
	g.develop("agt_1", "Replace the link", map[string]string{"CLAUDE.md": "Read AGENTS.md.\n"})
	s.Fetch()
	if got := s.Git("ls-tree", "origin/main", "CLAUDE.md"); !strings.HasPrefix(got, "100644 ") {
		t.Errorf("a link that was replaced is %s", got)
	}
}

func TestEditRefusesNamesThatCannotBe(t *testing.T) {
	g := newGateway(t)
	live := g.create("agt_1", map[string]string{"AGENTS.md": "one\n", "skills/a/SKILL.md": "a\n"})
	for name, c := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"above":              {map[string]string{"../x": "x"}, []string{`"../x" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"absolute":           {map[string]string{"/etc/passwd": "x"}, []string{`"/etc/passwd" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"empty":              {map[string]string{"": "x"}, []string{`"" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"the directory":      {map[string]string{".": "x"}, []string{`"." is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"in between":         {map[string]string{"a/../b": "x", "a//b": "x"}, []string{`"a/../b" is not a path in the directory. A path starts there, such as inbox/github.ts.`, `"a//b" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"a slash at the end": {map[string]string{"a/": deleted}, []string{`"a/" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"a zero byte":        {map[string]string{"a\x00100644": "x"}, []string{`"a\x00100644" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"not UTF-8":          {map[string]string{"a\xff": "x"}, []string{`"a\xff" is not a path in the directory. A path starts there, such as inbox/github.ts.`}},
		"too long":           {map[string]string{strings.Repeat("n", 256): "x"}, []string{`"` + strings.Repeat("n", 80) + `"… is too long a name: a path has at most 1,024 bytes, and each name in it 255. Rename the file.`}},
		".git":               {map[string]string{".git/config": "x", "a/.GIT": "x", "git~1/x": "x"}, []string{"git keeps the name .git/config for itself. Choose another.", "git keeps the name a/.GIT for itself. Choose another.", "git keeps the name git~1/x for itself. Choose another."}},
		"a file in a file":   {map[string]string{"AGENTS.md/more.md": "x"}, []string{"AGENTS.md is a file, so AGENTS.md/more.md cannot be in it. Delete AGENTS.md in the same commit, or choose another name."}},
		"a directory's name": {map[string]string{"skills/a": "x"}, []string{"skills/a is a directory, so it cannot be a file. Delete the files in it in the same commit, or choose another name."}},
		"both at once": {map[string]string{"b": "x", "b/c": "x"}, []string{
			"b is a directory, so it cannot be a file. Delete the files in it in the same commit, or choose another name.",
			"b is a file, so b/c cannot be in it. Delete b in the same commit, or choose another name."}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := g.commit(g.cache, "agt_1", directory.ByDeveloper, edit(directory.ByDeveloper, "Edit", c.files))
			if got := refusal(t, err); got != strings.Join(c.want, "\n") {
				t.Errorf("refused with\n%s\nwant\n%s", got, strings.Join(c.want, "\n"))
			}
		})
	}
	if got := g.live("agt_1").CommitID; got != live.CommitID {
		t.Errorf("live = %s, want %s", got, live.CommitID)
	}
}

func TestALongMessageIsCut(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "two\n")
	s.Git("add", "--all")
	s.Input(strings.NewReader("x"+strings.Repeat("ä", 20<<10)), "commit", "--quiet", "--file=-")
	v, err := s.push()
	if err != nil {
		t.Fatal(err)
	}
	if want := "x" + strings.Repeat("ä", 8<<10-1); v.Message != want {
		t.Errorf("the message has %d bytes, want %d", len(v.Message), len(want))
	}
	if got := g.live("agt_1").Message; got != v.Message {
		t.Errorf("the stored message has %d bytes", len(got))
	}
}
