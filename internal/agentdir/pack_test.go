// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPackUnpackDigest(t *testing.T) {
	tree := maintainer(links("CLAUDE.md", "AGENTS.md"), functions("docs/größe.md", "x", "docs/"+strings.Repeat("long/", 60)+"a.md", "y", "empty", ""))
	packed, err := Pack(tree)
	if err != nil {
		t.Fatal(err)
	}
	shuffled := slices.Clone(tree)
	slices.Reverse(shuffled)
	if again, err := Pack(shuffled); err != nil || !bytes.Equal(packed, again) {
		t.Errorf("packing the same files again gives something else: %v", err)
	}
	got, err := Unpack(packed)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Files(), tree.Files()) {
		t.Errorf("files\n%v\nwant\n%v", got.Files(), tree.Files())
	}
	for _, f := range tree.Files() {
		want, _ := tree.Read(f.Path)
		if b, err := got.Read(f.Path); err != nil || !bytes.Equal(b, want) {
			t.Errorf("%s: %q %v", f.Path, b, err)
		}
	}
	digest := func(tree Tree) string {
		d, err := Digest(tree)
		if err != nil || !strings.HasPrefix(d, "sha256:") || len(d) != 71 {
			t.Fatalf("%q %v", d, err)
		}
		return d
	}
	if digest(got) != digest(tree) {
		t.Error("the digest is not the same after unpacking")
	}
	seen := map[string]bool{digest(tree): true}
	for name, other := range map[string]fake{
		"content": tree.change("AGENTS.md", "Be long.\n"),
		"a path":  tree.without("AGENTS.md").with(functions("AGENT.md", "Be brief.\n")),
		"a mode":  tree.without("AGENTS.md").with(fake{{"AGENTS.md", ModeExecutable, "Be brief.\n"}}),
		"a link":  tree.without("empty").with(links("empty", "")),
		"a file":  tree.without("empty"),
	} {
		if d := digest(other); seen[d] {
			t.Errorf("another digest is needed when %s differs", name)
		} else {
			seen[d] = true
		}
	}
}

func TestPackLimitsTheArchive(t *testing.T) {
	noise := make([]byte, MaxArchive)
	rand.NewChaCha8([32]byte{}).Read(noise)
	_, err := Pack(maintainer(fake{{"skills/release/video.mp4", ModeFile, string(noise)}}))
	if want := "The template is 25 MiB when it is packed, more than the 25 MiB it may be. Its largest file is skills/release/video.mp4, 25 MiB. Take out what is not needed."; err == nil || err.Error() != want {
		t.Errorf("\n got %v\nwant %s", err, want)
	}
}

func archive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for _, h := range headers {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(w, zeros{}, h.Size); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestUnpackTakesWhatTarWrites(t *testing.T) {
	got, err := Unpack(archive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir}, tar.Header{Name: "./paddock.yaml", Typeflag: tar.TypeReg, Mode: 0o664, Uid: 1000},
		tar.Header{Name: "./skills/", Typeflag: tar.TypeDir}, tar.Header{Name: "./skills/run.sh", Typeflag: tar.TypeReg, Mode: 0o775}))
	if err != nil {
		t.Fatal(err)
	}
	if want := []File{{Path: "paddock.yaml", Mode: ModeFile}, {Path: "skills/run.sh", Mode: ModeExecutable}}; !slices.Equal(got.Files(), want) {
		t.Errorf("files %v, want %v", got.Files(), want)
	}
}

func TestUnpackRefusesHostileBundles(t *testing.T) {
	file := func(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644} }
	var many []tar.Header
	for i := range MaxFiles + 1 {
		many = append(many, file(fmt.Sprintf("f%d", i)))
	}
	whole, err := Pack(maintainer())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"nothing", nil, "The bundle is not a gzip tar: EOF."},
		{"no gzip", []byte("PK\x03\x04 a zip file"), "The bundle is not a gzip tar: gzip: invalid header."},
		{"half of it", whole[:len(whole)/2], "The bundle is cut off in "},
		{"a path that leaves", archive(t, file("../../etc/passwd")), "../../etc/passwd cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it."},
		{"an absolute path", archive(t, file("/etc/passwd")), "/etc/passwd cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it."},
		{"a link that leaves", archive(t, tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "../x"}), "a is a symbolic link to ../x, which is outside this directory. Put the file itself there instead."},
		{"a file behind a link", archive(t, tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"}, file("a/x")), "a is both a file and a directory."},
		{"a hard link", archive(t, tar.Header{Name: "a", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}), "a in the bundle is neither a file nor a symbolic link. Leave it out."},
		{"a device", archive(t, tar.Header{Name: "a", Typeflag: tar.TypeChar}), "a in the bundle is neither a file nor a symbolic link. Leave it out."},
		{"git's directory", archive(t, file(".git/config")), ".git/config uses a name that git keeps for itself. Rename it."},
		{"a file twice", archive(t, file("a"), file("./a")), "The bundle has a twice."},
		{"many files", archive(t, many...), "The bundle has more than 10,000 files, which is what a template may have."},
		{"a large file", archive(t, tar.Header{Name: "a", Typeflag: tar.TypeReg, Size: MaxBytes + 1}), "The bundle unpacks to more than 100 MiB, which is what a template may have."},
		{"many directories", archive(t, slices.Repeat([]tar.Header{{Name: "d/", Typeflag: tar.TypeDir}}, maxTar/512+1)...), "The bundle unpacks to more than 100 MiB, which is what a template may have."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Unpack(tc.data); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("\n got %v\nwant %s", err, tc.want)
			}
		})
	}
}

func TestDir(t *testing.T) {
	root := t.TempDir()
	write := func(p, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"paddock.yaml", ".gitignore", "docs/README.md", "docs/status/x", "a-b/c", "a/c", "z/memory", ".git/config", "lib/.git/HEAD", "README.md", "status/a", "memory/b", "sessions/c/d", "node_modules/e/f", "tools/node_modules/g"} {
		write(p, p, 0o644)
	}
	write("setup.sh", "true\n", 0o755)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("TOPSECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link": "docs", "out": outside, "secret": filepath.Join(outside, "secret")} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := Dir(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := ".gitignore a-b/c a/c docs/README.md docs/status/x link out paddock.yaml secret setup.sh z/memory"; paths(tree) != want {
		t.Errorf("files %s, want %s", paths(tree), want)
	}
	for _, f := range tree.Files() {
		content, err := tree.Read(f.Path)
		if err != nil || int64(len(content)) != f.Size || strings.Contains(string(content), "TOPSECRET") {
			t.Errorf("%s: %q %v", f.Path, content, err)
		}
		want := uint32(ModeFile)
		if f.Path == "setup.sh" {
			want = ModeExecutable
		} else if slices.Contains([]string{"link", "out", "secret"}, f.Path) {
			want = ModeLink
		}
		if f.Mode != want {
			t.Errorf("%s has mode %o, want %o", f.Path, f.Mode, want)
		}
	}
	if _, err := tree.Read("README.md"); err == nil {
		t.Error("README.md can be read")
	}
	if err := os.Remove(filepath.Join(root, "a", "c")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "a", "c")); err != nil {
		t.Fatal(err)
	}
	if b, err := tree.Read("a/c"); err == nil {
		t.Errorf("a file that became a link reads as %q", b)
	}
	if _, err := Dir(filepath.Join(root, "nothing")); err == nil {
		t.Error("a directory that is not there is read")
	}
}
