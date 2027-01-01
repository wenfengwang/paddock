// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

type rawEntry struct{ mode, name, id string }

func (s *sandbox) rawTree(entries ...rawEntry) string {
	s.t.Helper()
	var b bytes.Buffer
	for _, e := range entries {
		id, err := hex.DecodeString(e.id)
		if err != nil {
			s.t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %s\x00%s", e.mode, e.name, id)
	}
	return strings.TrimSpace(s.Input(&b, "hash-object", "-t", "tree", "-w", "--stdin", "--literally"))
}

func (s *sandbox) commitTree(tree string, parents ...string) string {
	s.t.Helper()
	args := []string{"commit-tree", tree, "-m", "by hand"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return s.Git(args...)
}

func (s *sandbox) blob(content string) string {
	s.t.Helper()
	return strings.TrimSpace(s.Input(strings.NewReader(content), "hash-object", "-w", "--stdin"))
}

func (s *sandbox) packOnly(ids ...string) []byte {
	s.t.Helper()
	return []byte(s.Input(strings.NewReader(strings.Join(ids, "\n")+"\n"), "pack-objects", "--stdout", "--quiet"))
}

const (
	packedBlob     = 3
	packedRefDelta = 7
)

type packedObject struct {
	kind    byte
	base    string
	content []byte
	says    int
}

func handmadePack(t *testing.T, objects ...packedObject) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("PACK")
	b.Write(binary.BigEndian.AppendUint32(nil, 2))
	b.Write(binary.BigEndian.AppendUint32(nil, uint32(len(objects))))
	for _, o := range objects {
		size := o.says
		if size == 0 {
			size = len(o.content)
		}
		first := o.kind<<4 | byte(size&15)
		if size >>= 4; size > 0 {
			b.WriteByte(first | 0x80)
			b.Write(binary.AppendUvarint(nil, uint64(size)))
		} else {
			b.WriteByte(first)
		}
		if o.base != "" {
			id, err := hex.DecodeString(o.base)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(id)
		}
		z := zlib.NewWriter(&b)
		if _, err := z.Write(o.content); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha1.Sum(b.Bytes())
	return append(b.Bytes(), sum[:]...)
}

func deltaOf(base, result int) []byte {
	delta := binary.AppendUvarint(binary.AppendUvarint(nil, uint64(base)), uint64(result))
	for result > 0 {
		n := min(result, base, 0xffffff)
		delta = append(delta, 0x80|0x10|0x20|0x40, byte(n), byte(n>>8), byte(n>>16))
		result -= n
	}
	return delta
}

func TestAPackThatIsNotWellIsRefused(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n", "skills/a/SKILL.md": "a\n"})
	s := g.sandbox("agt_1")
	live := s.Git("rev-parse", "origin/main")
	file := s.blob("something new\n")
	dir := s.rawTree(rawEntry{"100644", "x", file})
	missing := strings.Repeat("1", 40)
	on := func(tree string) func() (string, []byte) {
		return func() (string, []byte) {
			c := s.commitTree(tree, live)
			return c, s.packOnly(c, tree, dir, file)
		}
	}
	named := func(mode, name, id string) func() (string, []byte) { return on(s.rawTree(rawEntry{mode, name, id})) }
	good := s.commitTree(dir, live)

	for name, c := range map[string]struct {
		make func() (string, []byte)
		want string
	}{
		"no pack":              {func() (string, []byte) { return good, nil }, "this commit is broken: bad object " + good},
		"an empty pack":        {func() (string, []byte) { return good, s.Pack(good, good) }, "this commit is broken: bad object " + good},
		"not a pack":           {func() (string, []byte) { return good, []byte(strings.Repeat("no pack ", 10)) }, "this is not a pack"},
		"cut off":              {func() (string, []byte) { p := s.Pack(good, "origin/main"); return good, p[:len(p)/2] }, "this commit is broken: "},
		"without its checksum": {func() (string, []byte) { p := s.Pack(good, "origin/main"); return good, p[:len(p)-20] }, "this commit is broken: "},
		"a byte changed": {func() (string, []byte) {
			p := s.Pack(good, "origin/main")
			p[len(p)-1] ^= 1
			return good, p
		}, "this commit is broken: pack is corrupted (SHA1 mismatch)"},
		"an object of another size": {func() (string, []byte) {
			return good, handmadePack(t, packedObject{kind: packedBlob, content: bytes.Repeat([]byte("a"), 1000), says: 10})
		}, "an object does not have the size it says"},
		"a delta without its base": {func() (string, []byte) {
			return good, handmadePack(t, packedObject{kind: packedRefDelta, base: missing, content: deltaOf(10, 10)})
		}, "this commit is broken: "},
		"a file's id":    {func() (string, []byte) { return file, s.packOnly(file) }, "this commit is broken: the id does not name a commit"},
		"a tree's id":    {func() (string, []byte) { return dir, s.packOnly(dir, file) }, "this commit is broken: the id does not name a commit"},
		"a missing file": {func() (string, []byte) { return good, s.packOnly(good, dir) }, "this commit is broken: "},
		"a missing tree": {func() (string, []byte) { return good, s.packOnly(good, file) }, "this commit is broken: "},
		"a missing parent": {func() (string, []byte) {
			parent := s.commitTree(dir)
			c := s.commitTree(dir, parent)
			return c, s.packOnly(c, dir, file)
		}, "this commit is broken: "},
		".git":                               {named("100644", ".git", file), "hasDotgit"},
		".GIT":                               {named("40000", ".GIT", dir), "hasDotgit"},
		"git~1":                              {named("40000", "git~1", dir), "hasDotgit"},
		".git on HFS":                        {named("40000", ".g\u200cit", dir), "hasDotgit"},
		".git on NTFS":                       {named("100644", ".git::$INDEX_ALLOCATION", file), "hasDotgit"},
		"a directory above":                  {named("40000", "..", dir), "hasDotdot"},
		"a slash in a name":                  {named("100644", "../../etc/passwd", file), "fullPathname"},
		"no name":                            {named("100644", "", file), "empty filename in tree entry"},
		"a name twice":                       {on(s.rawTree(rawEntry{"100644", "a", file}, rawEntry{"100644", "a", file})), "duplicateEntries"},
		"a file and a directory of one name": {on(s.rawTree(rawEntry{"100644", "a", file}, rawEntry{"40000", "a", dir})), "duplicateEntries"},
	} {
		t.Run(name, func(t *testing.T) {
			commit, pack := c.make()
			_, err := g.push("agt_1", commit, pack)
			if got := refusal(t, err); !strings.Contains(got, c.want) || !strings.HasSuffix(got, ". Run git reset --soft $(git merge-base origin/main HEAD), then commit again.") {
				t.Errorf("refused with %q, want %q in it", got, c.want)
			}
			if got := g.live("agt_1").CommitID; got != live {
				t.Errorf("live = %s, want %s", got, live)
			}
		})
	}
	if _, err := g.push("agt_1", good, s.Pack(good, "origin/main")); err != nil {
		t.Errorf("a good commit after all of them: %v", err)
	}
}

func TestACommitThatAddsTooMuchIsRefused(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	live := s.Git("rev-parse", "origin/main")
	const mib = 1 << 20
	file := func(name, letter string, size int) rawEntry {
		return rawEntry{"100644", name, s.blob(strings.Repeat(letter, size*mib))}
	}
	zeros := make([]byte, 20*mib)
	base := bytes.Repeat([]byte("0123456789abcdef"), mib/16)
	baseID := s.blob(string(base))
	bombs := []packedObject{{kind: packedBlob, content: base}}
	for range 20 {
		bombs = append(bombs, packedObject{kind: packedRefDelta, base: baseID, content: deltaOf(mib, 20*mib)})
	}
	for name, c := range map[string]func() (string, []byte){
		"one file": func() (string, []byte) {
			c := s.commitTree(s.rawTree(file("x", "a", 26)), live)
			return c, s.Pack(c, live)
		},
		"several files": func() (string, []byte) {
			c := s.commitTree(s.rawTree(file("x", "b", 13), file("y", "c", 13)), live)
			return c, s.Pack(c, live)
		},
		"files that are gone again": func() (string, []byte) {
			c := s.commitTree(s.rawTree(file("x", "b", 13), file("y", "c", 13)), live)
			c = s.commitTree(s.Git("rev-parse", live+"^{tree}"), c)
			return c, s.Pack(c, live)
		},
		"more than a pack may have": func() (string, []byte) { return live, make([]byte, 33*mib) },
		"more objects than a pack may have": func() (string, []byte) {
			return live, binary.BigEndian.AppendUint32([]byte("PACK\x00\x00\x00\x02"), 1<<31)
		},
		"a file that says it is huge": func() (string, []byte) {
			return live, handmadePack(t, packedObject{kind: packedBlob, content: []byte("small"), says: 1 << 40})
		},
		"small data that inflates": func() (string, []byte) {
			objects := make([]packedObject, 20)
			for i := range objects {
				objects[i] = packedObject{kind: packedBlob, content: zeros}
			}
			return live, handmadePack(t, objects...)
		},
		"a small delta of a huge file": func() (string, []byte) {
			return live, handmadePack(t, packedObject{kind: packedBlob, content: base}, packedObject{kind: packedRefDelta, base: baseID, content: deltaOf(mib, 1<<30)})
		},
		"many deltas of large files": func() (string, []byte) { return live, handmadePack(t, bombs...) },
	} {
		t.Run(name, func(t *testing.T) {
			commit, pack := c()
			_, err := g.push("agt_1", commit, pack)
			if got := refusal(t, err); !strings.HasPrefix(got, "this commit adds more than 25 MiB, the most one may add.") {
				t.Errorf("refused with %q", got)
			}
		})
	}
	t.Run("25 MiB are taken", func(t *testing.T) {
		kept := file("y", "d", 13)
		big := s.commitTree(s.rawTree(file("x", "e", 12), kept), live)
		if _, err := g.push("agt_1", big, s.Pack(big, live)); err != nil {
			t.Fatal(err)
		}
		added := file("z", "f", 13)
		tree := s.rawTree(kept, added)
		again := s.commitTree(tree, big)
		if _, err := g.push("agt_1", again, s.packOnly(again, tree, kept.id, added.id)); err != nil {
			t.Errorf("a pack with a file the gateway has already: %v", err)
		}
	})
}

func TestWhatOnlyTheFormForbidsIsListed(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	live := s.Git("rev-parse", "origin/main")
	file := s.blob("/etc/passwd")
	dir := s.rawTree(rawEntry{"100644", "SKILL.md", file})
	tree := s.rawTree(
		rawEntry{"100644", "Skills", file}, rawEntry{"120000", "link", file}, rawEntry{"160000", "module", live},
		rawEntry{"100600", "private", file}, rawEntry{"100755", "run.sh", file}, rawEntry{"40000", "skills", dir})
	commit := s.commitTree(tree, live)
	err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		c, err := g.taking(commit, bytes.NewReader(s.Pack(commit, live)))(t.Context(), r)
		if err != nil {
			return err
		}
		tree, err := r.Tree(t.Context(), c.ID)
		if err != nil {
			return err
		}
		want := []agentdir.File{
			{Path: "Skills", Mode: agentdir.ModeFile, Size: 11, ID: file},
			{Path: "link", Mode: agentdir.ModeLink, Size: 11, ID: file},
			{Path: "module", Mode: agentdir.ModeSubmodule, ID: live},
			{Path: "private", Mode: agentdir.ModeFile, Size: 11, ID: file},
			{Path: "run.sh", Mode: agentdir.ModeExecutable, Size: 11, ID: file},
			{Path: "skills/SKILL.md", Mode: agentdir.ModeFile, Size: 11, ID: file},
		}
		if got := tree.Files(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("files = %v, want %v", got, want)
		}
		if b, err := tree.Read("link"); err != nil || string(b) != "/etc/passwd" {
			t.Errorf("the link reads as %q, %v", b, err)
		}
		for _, path := range []string{"module", "skills", "SKILLS/SKILL.md", "nothing"} {
			if _, err := tree.Read(path); !errors.Is(err, directory.ErrNotFound) {
				t.Errorf("Read(%q): err = %v, want not found", path, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnEndlessDirectoryIsListedInPart(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	live := s.Git("rev-parse", "origin/main")
	billion := s.rawTree(rawEntry{"100644", "x", s.blob("x")})
	for range 9 {
		var entries []rawEntry
		for i := range 10 {
			entries = append(entries, rawEntry{"40000", fmt.Sprint(i), billion})
		}
		billion = s.rawTree(entries...)
	}
	commit := s.commitTree(billion, live)
	err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		c, err := g.taking(commit, bytes.NewReader(s.Pack(commit, live)))(t.Context(), r)
		if err != nil {
			return err
		}
		tree, err := r.Tree(t.Context(), c.ID)
		if err != nil {
			return err
		}
		if n := len(tree.Files()); n <= agentdir.MaxFiles || n > 1e6 {
			t.Errorf("%d files are listed, want more than a commit may have and no billion", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestANameThatIsTooLongIsRefused(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	live := s.Git("rev-parse", "origin/main")
	file := s.blob("x")
	deep := s.rawTree(rawEntry{"100644", "x", file})
	for range 10 {
		deep = s.rawTree(rawEntry{"40000", strings.Repeat("d", 200), deep})
	}
	for name, c := range map[string]struct{ tree, want string }{
		"a long path": {deep, `"` + strings.Repeat("d", 80) + `"… is too long a name: a path has at most 1,024 bytes, and each name in it 255. Rename the file.`},
		"a long name": {s.rawTree(rawEntry{"100644", strings.Repeat("n", 256), file}), `"` + strings.Repeat("n", 80) + `"… is too long a name: a path has at most 1,024 bytes, and each name in it 255. Rename the file.`},
	} {
		t.Run(name, func(t *testing.T) {
			commit := s.commitTree(c.tree, live)
			_, err := g.push("agt_1", commit, s.Pack(commit, live))
			if got := refusal(t, err); got != c.want {
				t.Errorf("refused with %q, want %q", got, c.want)
			}
		})
	}
}

func TestATroubleOfTheMachineIsNoRefusal(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "two\n")
	id := s.Commit("Two")
	pack := s.Pack(id, "origin/main")
	if os.Geteuid() != 0 {
		var refused *directory.Refusal
		_, err := g.commit(g.cache, "agt_1", directory.ByAgent, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
			for _, dir := range g.glob("work-*/objects/pack") {
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(dir, 0o700)
			}
			return g.taking(id, bytes.NewReader(pack))(ctx, r)
		})
		if err == nil || errors.As(err, &refused) {
			t.Errorf("without a place to write: err = %v, want an error that is no refusal", err)
		}
	}
	_, err := g.commit(g.cache, "agt_1", directory.ByAgent, g.taking(id, iotest.TimeoutReader(bytes.NewReader(pack))))
	if !errors.Is(err, iotest.ErrTimeout) {
		t.Errorf("a pack that breaks off: err = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, err = g.commit(g.cache, "agt_1", directory.ByAgent, func(_ context.Context, r *directory.Repo) (*directory.Commit, error) {
		cancel()
		return g.taking(id, bytes.NewReader(pack))(ctx, r)
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a caller who is gone: err = %v", err)
	}
	if _, err := s.push(); err != nil {
		t.Errorf("the same push again: %v", err)
	}
}

func (g *gateway) glob(pattern string) []string {
	g.t.Helper()
	found, err := filepath.Glob(filepath.Join(g.dir, "paddock-directory-*", pattern))
	if err != nil {
		g.t.Fatal(err)
	}
	return found
}
