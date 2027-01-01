// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type fake []struct {
	path    string
	mode    uint32
	content string
}

func (f fake) Files() []File {
	var out []File
	for _, e := range f {
		out = append(out, File{Path: e.path, Mode: e.mode, Size: int64(len(e.content))})
	}
	sortFiles(out)
	return out
}

func (f fake) Read(p string) ([]byte, error) {
	for _, e := range f {
		if e.path == p {
			return []byte(e.content), nil
		}
	}
	return nil, errors.New("no file " + p)
}

func (f fake) with(more ...fake) fake {
	return slices.Concat(append([]fake{f}, more...)...)
}

func files(paths ...string) fake {
	f := make(fake, len(paths))
	for i, p := range paths {
		f[i].path, f[i].mode, f[i].content = p, ModeFile, "x"
	}
	return f
}

func links(pairs ...string) fake {
	f := make(fake, len(pairs)/2)
	for i := range f {
		f[i].path, f[i].mode, f[i].content = pairs[2*i], ModeLink, pairs[2*i+1]
	}
	return f
}

func TestSkillFilesFollowsLinks(t *testing.T) {
	tree := files("skills/a/SKILL.md", "skills/a/run.sh", "docs/x.md", "docs/y/z.md", "shared/b/SKILL.md").with(links(
		"skills/a/x.md", "../../docs/x.md", "skills/a/docs", "../../docs", "skills/b", "../shared/b", "skills/a/gone", "../../nothing"))
	for dir, want := range map[string]string{
		"skills/a": "SKILL.md docs/x.md docs/y/z.md run.sh x.md",
		"skills/b": "SKILL.md",
		"skills/c": "",
	} {
		got, err := SkillFiles(tree, dir)
		names := make([]string, 0, len(got))
		for n := range got {
			names = append(names, n)
		}
		slices.Sort(names)
		if err != nil || strings.Join(names, " ") != want {
			t.Errorf("%s: %v %v, want %s", dir, names, err, want)
		}
	}
	listed, err := Files(tree)
	var names []string
	for _, f := range listed {
		if content, ok, _ := Open(tree, f.Path); !ok || f.Size != int64(len(content)) {
			t.Errorf("%s has %d bytes and is read as %q, %v", f.Path, f.Size, content, ok)
		}
		names = append(names, f.Path)
	}
	if want := "docs/x.md docs/y/z.md shared/b/SKILL.md skills/a/SKILL.md skills/a/run.sh skills/a/x.md"; err != nil || strings.Join(names, " ") != want {
		t.Errorf("the files are %v %v, want %s", names, err, want)
	}
}

type committed struct{ fake }

func (c committed) Files() []File {
	out := c.fake.Files()
	for i, f := range out {
		content, _ := c.Read(f.Path)
		out[i].ID = string(content)
	}
	return out
}

func TestDigestsAreOfWhatLinksLeadTo(t *testing.T) {
	d := &linkv1.Definition{Instructions: "CLAUDE.md", Setup: "setup.sh", SkillPaths: map[string]string{"a": "skills/a", "b": "skills/b"}}
	was := files("AGENTS.md", "setup.sh", "notes.md", "docs/x.md", "skills/a/SKILL.md", "shared/b/SKILL.md").with(links(
		"CLAUDE.md", "AGENTS.md", "skills/a/x.md", "../../docs/x.md", "skills/b", "../shared/b", "skills/a/gone", "../../nothing"))
	before, err := Digests(committed{was}, d)
	if err != nil || len(before) != 4 {
		t.Fatalf("%v %v", before, err)
	}
	for _, tc := range []struct {
		name string
		is   fake
		want string
	}{
		{"nothing", was, ""},
		{"a file that is not named", was.change("notes.md", "y"), ""},
		{"what the instructions link to", was.change("AGENTS.md", "y"), "CLAUDE.md"},
		{"what a skill links to", was.change("docs/x.md", "y"), "skills/a"},
		{"what the directory of a skill links to", was.change("shared/b/SKILL.md", "y"), "skills/b"},
		{"the same file in the place of a link", was.without("skills/a/x.md").with(files("skills/a/x.md")), ""},
		{"a file that may be run now", was.without("setup.sh").with(fake{{"setup.sh", ModeExecutable, "x"}}), "setup.sh"},
		{"another name", was.without("skills/a/SKILL.md").with(files("skills/a/SKILLS.md")), "skills/a"},
		{"a link that leads to something now", was.with(files("nothing")), "skills/a"},
	} {
		after, err := Digests(committed{tc.is}, d)
		var changed []string
		for _, p := range slices.Sorted(maps.Keys(before)) {
			if after[p] != before[p] {
				changed = append(changed, p)
			}
		}
		if got := strings.Join(changed, " "); err != nil || got != tc.want {
			t.Errorf("%s: %q changed, want %q: %v", tc.name, got, tc.want, err)
		}
	}
}

func TestLinksThatLoopEnd(t *testing.T) {
	tree := files("skills/a/SKILL.md")
	for i := range 20 {
		for j := range 20 {
			tree = append(tree, links(fmt.Sprintf("skills/a/d%d/l%d", i, j), fmt.Sprintf("../d%d", j))...)
		}
	}
	if _, err := SkillFiles(tree, "skills/a"); !errors.Is(err, errManyFiles) {
		t.Errorf("err %v", err)
	}
	tree = tree.with(fake{{FileName, ModeFile, "name: a\nharness: pi\nconfig: {skills: [{name: a, path: skills/a}]}\n"}})
	d := mustRead(t, tree)
	problems, err := Check(tree, d)
	_, _, released, failed := Release(tree, d)
	for _, got := range [][]string{problems, released} {
		if len(got) != 1 || !strings.HasPrefix(got[0], "The skill a has more than 10,000 files behind") {
			t.Errorf("%v", got)
		}
	}
	if err := errors.Join(err, failed); err != nil {
		t.Error(err)
	}
}
