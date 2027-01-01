// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestDiff(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "one\ntwo\n", "gone.md": "gone\n"})
	second := g.develop("agt_1", "Change", map[string]string{
		"AGENTS.md": "one\n2\n", "gone.md": deleted, "名前.md": "neu\n", "latin.txt": "gr\xfc\xdfe\n", "image.png": "\x89PNG\x00\x01",
	})
	third := g.develop("agt_1", "Add a lot", map[string]string{"large.txt": strings.Repeat("a line of a large file\n", 60_000)})
	diff := func(from, to string) (diff string, truncated bool) {
		t.Helper()
		err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) (err error) {
			diff, truncated, err = r.Diff(t.Context(), from, to)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return diff, truncated
	}
	got, truncated := diff(first.CommitID, second.CommitID)
	for _, want := range []string{"--- a/AGENTS.md\n+++ b/AGENTS.md\n@@ -1,2 +1,2 @@\n one\n-two\n+2\n", "deleted file mode 100644\n", "+++ b/名前.md\n@@ -0,0 +1 @@\n+neu\n", "+gr\uFFFDe\n", "Binary files /dev/null and b/image.png differ\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("diff lacks %q:\n%s", want, got)
		}
	}
	if truncated {
		t.Error("a short diff is truncated")
	}
	if got, _ := diff("", first.CommitID); !strings.Contains(got, "new file mode 100644\n") || !strings.Contains(got, "+one\n+two\n") {
		t.Errorf("the first commit's diff = %s", got)
	}
	if got, truncated := diff(first.CommitID, first.CommitID); got != "" || truncated {
		t.Errorf("the diff of a commit with itself = %q, %v", got, truncated)
	}
	got, truncated = diff(second.CommitID, third.CommitID)
	if !truncated || len(got) > 1<<20 || len(got) < 1<<20-100 || !strings.HasSuffix(got, "\n+a line of a large file\n") {
		t.Errorf("a long diff has %d bytes, truncated %v, and ends with %q", len(got), truncated, got[max(0, len(got)-40):])
	}
}

func TestStat(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"inbox/github.ts": "one\ntwo\n", "skills/triage/SKILL.md": "a\nb\nc\n", "名前.md": "a\nb\nc\nd\n"})
	second := g.develop("agt_1", "Change", map[string]string{"inbox/github.ts": "one\n2\n3\n", "skills/triage/SKILL.md": deleted, "image.png": "\x89PNG\x00\x01",
		"名前.md": deleted, "docs/名前.md": "a\nb\nc\nd\n"})
	many := map[string]string{}
	for i := range 30 {
		many[fmt.Sprintf("notes/%02d.md", i)] = "a\n"
	}
	third := g.develop("agt_1", "Add a lot", many)
	stat := func(from, to string) (stat []string) {
		t.Helper()
		if err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) (err error) {
			stat, err = r.Stat(t.Context(), from, to)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return stat
	}
	want := []string{
		" 名前.md => docs/名前.md |   0",
		" image.png               | Bin 0 -> 6 bytes",
		" inbox/github.ts         |   3 ++-",
		" skills/triage/SKILL.md  |   3 ---",
	}
	if got := stat(first.CommitID, second.CommitID); !slices.Equal(got, want) {
		t.Errorf("the statistics are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := stat(first.CommitID, first.CommitID); len(got) != 0 {
		t.Errorf("the statistics of a commit with itself are %q", got)
	}
	lines := stat(second.CommitID, third.CommitID)
	if len(lines) != 21 || lines[19] != " notes/19.md | 1 +" || lines[20] != " ..." {
		t.Errorf("the statistics of 30 files have %d lines and end with %q", len(lines), lines[max(0, len(lines)-2):])
	}
}

func TestWhatIsTheSameInTwoVersions(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "one\n", "skills/a/SKILL.md": "a\n", "skills/a/run.sh": "true\n", "skills/ab/SKILL.md": "ab\n"})
	second := g.develop("agt_1", "Change", map[string]string{"skills/a/run.sh": "false\n", "skills/new/SKILL.md": "new\n"})
	err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		a, err := r.Tree(t.Context(), first.CommitID)
		if err != nil {
			return err
		}
		b, err := r.Tree(t.Context(), second.CommitID)
		if err != nil {
			return err
		}
		named := &linkv1.Definition{Instructions: "AGENTS.md", Setup: "nothing", SkillPaths: map[string]string{"a": "skills/a", "ab": "skills/ab", "new": "skills/new", "all": "skills"}}
		was, err := agentdir.Digests(a, named)
		if err != nil {
			return err
		}
		is, err := agentdir.Digests(b, named)
		if err != nil {
			return err
		}
		for path, want := range map[string]bool{"AGENTS.md": true, "skills/a": false, "skills/ab": true, "skills/new": false, "skills": false, "nothing": true} {
			if got := is[path] == was[path]; got != want || is[path] == "" {
				t.Errorf("%q is the same = %v, want %v", path, got, want)
			}
		}
		if got, want := b.Changes(a), []directory.Change{{Path: "skills/a/run.sh"}, {Path: "skills/new/SKILL.md", Added: true}}; !slices.Equal(got, want) {
			t.Errorf("changes = %+v, want %+v", got, want)
		}
		if got, want := a.Changes(b), []directory.Change{{Path: "skills/a/run.sh"}, {Path: "skills/new/SKILL.md", Deleted: true}}; !slices.Equal(got, want) {
			t.Errorf("changes back = %+v, want %+v", got, want)
		}
		nothing, err := r.Tree(t.Context(), "")
		if got := a.Changes(nothing); err != nil || len(got) != 4 || !got[0].Added {
			t.Errorf("changes of the first version = %+v, %v, want its four files", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestATreeReadsFilesOfAnySize(t *testing.T) {
	g := newGateway(t)
	files := map[string]string{"empty.md": "", "large.txt": strings.Repeat("0123456789abcdef", 1<<16), "same/a.md": "same\n", "same/b.md": "same\n"}
	for i := range 200 {
		files[fmt.Sprintf("notes/%03d.md", i)] = strings.Repeat(fmt.Sprintln(i), 8<<10)
	}
	g.create("agt_1", files)
	got := g.read(g.cache, "agt_1", "")
	if len(got) != len(files) {
		t.Fatalf("%d files, want %d", len(got), len(files))
	}
	for path, want := range files {
		if got[path] != want {
			t.Errorf("%s has %d bytes, want %d", path, len(got[path]), len(want))
		}
	}
}
