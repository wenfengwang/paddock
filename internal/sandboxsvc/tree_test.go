// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const testCap = 1 << 30

func writeTree(t *testing.T, f *fixture, path string, renames map[string]string, data []byte) (*svcv1.WriteTreeResponse, error) {
	t.Helper()
	return writeTreeWith(t, f, &svcv1.WriteTreeHeader{Path: path, Renames: renames, MaxBytes: testCap}, data)
}

func writeTreeWith(t *testing.T, f *fixture, h *svcv1.WriteTreeHeader, data []byte) (*svcv1.WriteTreeResponse, error) {
	t.Helper()
	ws, err := f.c.WriteTree(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Send(&svcv1.WriteTreeRequest{Part: &svcv1.WriteTreeRequest_Header{Header: h}}); err != nil {
		t.Fatal(err)
	}
	for len(data) > 0 {
		n := min(len(data), 1000)
		if err := ws.Send(&svcv1.WriteTreeRequest{Part: &svcv1.WriteTreeRequest_Data{Data: data[:n]}}); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		data = data[n:]
	}
	return ws.CloseAndRecv()
}

func readTreeWith(t *testing.T, f *fixture, path string, maxBytes int64, exclude ...string) ([]byte, error) {
	t.Helper()
	rs, err := f.c.ReadTree(f.ctx, &svcv1.ReadTreeRequest{Path: path, MaxBytes: maxBytes, Exclude: exclude})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for {
		c, err := rs.Recv()
		if errors.Is(err, io.EOF) {
			return buf.Bytes(), nil
		}
		if err != nil {
			return buf.Bytes(), err
		}
		buf.Write(c.GetData())
	}
}

func readTree(t *testing.T, f *fixture, path string) []byte {
	t.Helper()
	b, err := readTreeWith(t, f, path, testCap)
	if err != nil {
		t.Fatalf("read the tree: %v", err)
	}
	return b
}

func tarOf(hs ...*tar.Header) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hs {
		tw.WriteHeader(h)
		if h.Typeflag == tar.TypeReg {
			tw.Write(make([]byte, h.Size))
		}
	}
	tw.Close()
	return buf.Bytes()
}

func homeOf(f *fixture) string { return filepath.Join(f.dir, "home", "user") }

func put(t *testing.T, p, body string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func message(err error) string { return status.Convert(err).Message() }

func TestTreeCopiesEveryFileWithTheRenames(t *testing.T) {
	src, dst := startAt(t, "*"), startAt(t, "*")
	home := homeOf(src)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for p, body := range map[string]string{
		"workspace/app/main.go":                        "package main\n",
		".paddock/sessions/ses_a/projects/-w/hs.jsonl": "{}\n",
		".paddock/sessions/ses_other_kept/x":           "y",
		".paddock/memory/notes.md":                     "remember",
		"big.bin":                                      string(bytes.Repeat([]byte{7}, 300<<10)),
	} {
		full := filepath.Join(home, p)
		put(t, full, body, 0o640)
		if err := os.Chtimes(full, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("workspace/app", filepath.Join(home, "app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(home, "workspace", "app"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(home, "workspace", "app"), 0o755) })
	odd := []string{" -a name", "ключ/日本", "line\nbreak", strings.Repeat("n", 200) + "/" + strings.Repeat("m", 200)}
	if runtime.GOOS == "linux" {
		odd = append(odd, "not\xffutf8")
	}
	for _, name := range odd {
		put(t, filepath.Join(home, name), name, 0o644)
	}
	ln, err := net.Listen("unix", filepath.Join(home, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	stream := readTree(t, src, "/home/user")
	out, err := writeTree(t, dst, "/home/user", map[string]string{".paddock/sessions/ses_a": ".paddock/sessions/ses_b"}, stream)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetBytes() != int64(len(stream)) {
		t.Fatalf("wrote %d bytes of %d", out.GetBytes(), len(stream))
	}
	got := homeOf(dst)
	t.Cleanup(func() { os.Chmod(filepath.Join(got, "workspace", "app"), 0o755) })
	b, err := os.ReadFile(filepath.Join(got, ".paddock/sessions/ses_b/projects/-w/hs.jsonl"))
	if err != nil || string(b) != "{}\n" {
		t.Fatalf("the renamed session home: %q %v", b, err)
	}
	if target, err := os.Readlink(filepath.Join(got, ".paddock/sessions/ses_a")); err != nil || target != "ses_b" {
		t.Fatalf("the old session home links to %q: %v", target, err)
	}
	b, err = os.ReadFile(filepath.Join(got, ".paddock/sessions/ses_a/projects/-w/hs.jsonl"))
	if err != nil || string(b) != "{}\n" {
		t.Fatalf("a file read through the old session home: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(got, ".paddock/sessions/ses_other_kept/x")); err != nil {
		t.Fatalf("a directory the renames do not name: %v", err)
	}
	fi, err := os.Stat(filepath.Join(got, "workspace/app/main.go"))
	if err != nil || fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(old) {
		t.Fatalf("main.go: %v %v", fi, err)
	}
	if di, err := os.Stat(filepath.Join(got, "workspace/app")); err != nil || di.Mode().Perm() != 0o555 {
		t.Fatalf("a read-only directory: %v %v", di, err)
	}
	if target, err := os.Readlink(filepath.Join(got, "app")); err != nil || target != "workspace/app" {
		t.Fatalf("the link: %q %v", target, err)
	}
	for _, name := range odd {
		if b, err := os.ReadFile(filepath.Join(got, name)); err != nil || string(b) != name {
			t.Errorf("the file %q: %q %v", name, b, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(got, "sock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket: %v", err)
	}
}

func TestTreeKeepsOnlyThePermissionBits(t *testing.T) {
	src, dst := startAt(t, "*"), startAt(t, "*")
	home := homeOf(src)
	put(t, filepath.Join(home, "g", "run"), "#!/bin/sh\n", 0o755)
	if err := os.Mkdir(filepath.Join(home, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	special := fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	for name, mode := range map[string]fs.FileMode{
		"g/run": 0o755 | fs.ModeSetuid,
		"g":     0o755 | fs.ModeSetgid,
		"tmp":   0o777 | fs.ModeSticky,
	} {
		if err := os.Chmod(filepath.Join(home, name), mode); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(home, name)); err != nil || fi.Mode()&special != mode&special {
			t.Fatalf("set up %s: %v %v", name, fi.Mode(), err)
		}
	}

	if _, err := writeTree(t, dst, "/home/user", nil, readTree(t, src, "/home/user")); err != nil {
		t.Fatal(err)
	}
	for name, perm := range map[string]fs.FileMode{"g/run": 0o755, "g": 0o755, "tmp": 0o777} {
		fi, err := os.Lstat(filepath.Join(homeOf(dst), name))
		if err != nil || fi.Mode().Perm() != perm || fi.Mode()&special != 0 {
			t.Errorf("%s: %v %v", name, fi.Mode(), err)
		}
	}
}

// The stream comes from a sandbox whose programs the agent can replace.
func TestWriteTreeChangesNothingOutside(t *testing.T) {
	reg := func(name string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}
	}
	dir := func(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700} }
	link := func(name, to string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}
	}
	hard := func(name, to string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: to}
	}
	for name, entries := range map[string]func(out, up string) []*tar.Header{
		"an absolute name":                     func(out, _ string) []*tar.Header { return []*tar.Header{reg(out + "/new"), reg(out + "/secret")} },
		"a parent path":                        func(_, up string) []*tar.Header { return []*tar.Header{reg(up + "/new")} },
		"a nested parent":                      func(_, up string) []*tar.Header { return []*tar.Header{dir("a"), reg("a/../" + up + "/new")} },
		"a directory at a parent path":         func(_, up string) []*tar.Header { return []*tar.Header{dir(up + "/new"), dir(up)} },
		"a file under a link":                  func(out, _ string) []*tar.Header { return []*tar.Header{link("l", out), reg("l/new"), reg("l/secret")} },
		"a file under a relative link":         func(_, up string) []*tar.Header { return []*tar.Header{link("l", up), reg("l/new"), reg("l/secret")} },
		"a file under a link to a link":        func(out, _ string) []*tar.Header { return []*tar.Header{link("a", "b"), link("b", out), reg("a/new")} },
		"a link in place of a directory":       func(out, _ string) []*tar.Header { return []*tar.Header{dir("l"), link("l", out), reg("l/new")} },
		"a directory in place of a link":       func(out, _ string) []*tar.Header { return []*tar.Header{link("l", out), dir("l"), reg("l/new")} },
		"a file in place of a link":            func(out, _ string) []*tar.Header { return []*tar.Header{link("f", out+"/secret"), reg("f")} },
		"a file in place of a link to nothing": func(out, _ string) []*tar.Header { return []*tar.Header{link("f", out+"/new"), reg("f")} },
		"a hard link":                          func(out, _ string) []*tar.Header { return []*tar.Header{hard("h", out+"/secret"), reg("h")} },
		"a relative hard link":                 func(_, up string) []*tar.Header { return []*tar.Header{hard("h", up+"/secret")} },
		"a hard link through a link": func(out, _ string) []*tar.Header {
			return []*tar.Header{link("l", out), hard("h", "l/secret"), reg("h")}
		},
		"a hard link to a link": func(out, _ string) []*tar.Header {
			return []*tar.Header{link("l", out+"/secret"), hard("h", "l"), reg("h")}
		},
		"a file under a hard link to a link":       func(out, _ string) []*tar.Header { return []*tar.Header{link("l", out), hard("h", "l"), reg("h/new")} },
		"a path through a link already there":      func(out, _ string) []*tar.Header { return []*tar.Header{reg("there/new"), reg("there/secret")} },
		"a hard link through a link already there": func(out, _ string) []*tar.Header { return []*tar.Header{hard("h", "there/secret")} },
	} {
		dst := startAt(t, "*")
		outside := filepath.Join(dst.dir, "outside")
		put(t, filepath.Join(outside, "secret"), "SECRET", 0o640)
		if err := os.MkdirAll(homeOf(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(homeOf(dst), "there")); err != nil {
			t.Fatal(err)
		}
		_, err := writeTree(t, dst, "/home/user", nil, tarOf(entries(outside, "../../outside")...))
		left, _ := os.ReadDir(outside)
		fi, serr := os.Stat(filepath.Join(outside, "secret"))
		b, _ := os.ReadFile(filepath.Join(outside, "secret"))
		if di, _ := os.Stat(outside); len(left) != 1 || serr != nil || fi.Mode() != 0o640 || string(b) != "SECRET" || di.Mode().Perm() != 0o755 {
			t.Errorf("%s: outside are %v, %v %q (%v)", name, left, fi, b, err)
		}
		if fi != nil && fi.Sys().(*syscall.Stat_t).Nlink != 1 {
			t.Errorf("%s: the tree has a hard link to a file outside (%v)", name, err)
		}
	}

	dst := startAt(t, "*")
	put(t, filepath.Join(homeOf(dst), "a"), "", 0o644)
	if _, err := writeTree(t, dst, "/home/user", map[string]string{"a": "../b"}, tarOf()); err == nil {
		t.Error("a rename out of the tree went through")
	}
	if _, err := os.Lstat(filepath.Join(homeOf(dst), "a")); err != nil {
		t.Errorf("the file that was to be moved out of the tree: %v", err)
	}
}

func TestWriteTreeSaysWhatTarSays(t *testing.T) {
	_, err := writeTree(t, startAt(t, "*"), "/home/user", nil, bytes.Repeat([]byte("no tar "), 512))
	if err == nil || !strings.Contains(err.Error(), "archive") {
		t.Errorf("bytes that are no archive: %v", err)
	}
}

func TestWriteTreeDoesNotChmodALinkTarget(t *testing.T) {
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "file")
	put(t, target, "theirs", 0o644)
	dst := startAt(t, "*")
	home := homeOf(dst)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "ld")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, "lf")); err != nil {
		t.Fatal(err)
	}
	data := tarOf(&tar.Header{Name: "ld", Typeflag: tar.TypeDir, Mode: 0o700},
		&tar.Header{Name: "lf", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1})
	if _, err := writeTree(t, dst, "/home/user", nil, data); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("the outside directory: %v %v", fi, err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("the outside file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "theirs" {
		t.Fatalf("the outside file was written: %q", b)
	}
	for name, perm := range map[string]fs.FileMode{"ld": fs.ModeDir | 0o700, "lf": 0o600} {
		if fi, err := os.Lstat(filepath.Join(home, name)); err != nil || fi.Mode() != perm {
			t.Fatalf("%s: %v %v", name, fi, err)
		}
	}
}

func TestReadTreeLeavesOutTheExcludedPaths(t *testing.T) {
	src, dst := startAt(t, "*"), startAt(t, "*")
	home := homeOf(src)
	for _, p := range []string{
		".paddock/AGENTS.md", ".paddock/README.md", ".paddock/status/agent.json", ".paddock/status/inbox/github/000001.json",
		".paddock/statusline", ".paddock/skills/a/status/x", "workspace/README.md", "workspace/status/x",
		"workspace/.paddock/README.md", "workspace/.paddock/status/x",
	} {
		put(t, filepath.Join(home, p), p, 0o644)
	}
	stream, err := readTreeWith(t, src, "/home/user", testCap, ".paddock/README.md", ".paddock/status", ".paddock/none")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeTree(t, dst, "/home/user", nil, stream); err != nil {
		t.Fatal(err)
	}
	var files []string
	filepath.WalkDir(homeOf(dst), func(p string, e fs.DirEntry, _ error) error {
		if p, _ = filepath.Rel(homeOf(dst), p); !e.IsDir() || p == ".paddock/status" {
			files = append(files, p)
		}
		return nil
	})
	want := []string{".paddock/AGENTS.md", ".paddock/skills/a/status/x", ".paddock/statusline",
		"workspace/.paddock/README.md", "workspace/.paddock/status/x", "workspace/README.md", "workspace/status/x"}
	if !slices.Equal(files, want) {
		t.Fatalf("the copied files %v; want %v", files, want)
	}
}

func TestATreeBehindALinkIsCopied(t *testing.T) {
	src, dst := startAt(t, "*"), startAt(t, "*")
	for _, f := range []*fixture{src, dst} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(homeOf(f)), 0o755), os.Mkdir(filepath.Join(f.dir, "disk"), 0o755), os.Symlink("../disk", homeOf(f))); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(homeOf(src), "a", "file"), "x", 0o644)
	stream := readTree(t, src, "/home/user")
	if _, err := writeTreeWith(t, dst, &svcv1.WriteTreeHeader{Path: "/home/user", MaxBytes: testCap, RequireEmpty: true}, stream); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst.dir, "disk", "a", "file")); err != nil || string(b) != "x" {
		t.Fatalf("the copy: %q %v", b, err)
	}
}

func TestReadTreeNamesAFileThatItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	src := startAt(t, "*")
	put(t, filepath.Join(homeOf(src), "locked"), "x", 0o000)
	if _, err := readTreeWith(t, src, "/home/user", testCap); err == nil || !strings.Contains(message(err), "locked") || !strings.Contains(message(err), "permission denied") {
		t.Fatalf("a file without permissions: %v", err)
	}
}

func TestReadTreeLeavesOutWhatVanishesMeanwhile(t *testing.T) {
	src, outside := startAt(t, "*"), t.TempDir()
	home, comes := homeOf(src), filepath.Join(homeOf(src), "m", "comes")
	put(t, filepath.Join(outside, "secret"), "SECRET", 0o644)
	for i := range 300 {
		put(t, filepath.Join(home, string("amz"[i%3]), fmt.Sprint(i)), "STAYS", 0o644)
	}
	done, over := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(over)
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			if i%2 == 0 {
				os.MkdirAll(filepath.Join(comes, "deep"), 0o755)
				os.WriteFile(filepath.Join(comes, "deep", "file"), []byte("y"), 0o644)
				os.WriteFile(filepath.Join(comes, "secret"), []byte("y"), 0o644)
				os.Remove(filepath.Join(comes, "secret"))
				os.Symlink(filepath.Join(outside, "secret"), filepath.Join(comes, "secret"))
				os.RemoveAll(comes)
			} else {
				os.Symlink(outside, comes)
				os.Remove(comes)
			}
		}
	}()
	defer func() { close(done); <-over }()
	for i := range 100 {
		stream := readTree(t, src, "/home/user")
		if n := bytes.Count(stream, []byte("STAYS")); n != 300 || bytes.Contains(stream, []byte("SECRET")) {
			t.Fatalf("copy %d has %d of 300 files, or one from outside", i, n)
		}
	}
}

func TestAFileThatGrowsOrShrinksWhileItIsReadDoesNotEndTheCopy(t *testing.T) {
	for change, size := range map[string]int64{"grows": 32 << 20, "shrinks": 1 << 20} {
		src, dst := startAt(t, "*"), startAt(t, "*")
		log := filepath.Join(homeOf(src), "log")
		put(t, log, strings.Repeat("x", 16<<20), 0o644)
		rs, err := src.c.ReadTree(src.ctx, &svcv1.ReadTreeRequest{Path: "/home/user", MaxBytes: testCap})
		if err != nil {
			t.Fatal(err)
		}
		var stream []byte
		for {
			c, err := rs.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", change, err)
			}
			if len(stream) == 0 {
				if err := os.Truncate(log, size); err != nil {
					t.Fatal(err)
				}
			}
			stream = append(stream, c.GetData()...)
		}
		if _, err := writeTree(t, dst, "/home/user", nil, stream); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(filepath.Join(homeOf(dst), "log")); err != nil || fi.Size() != 16<<20 {
			t.Fatalf("%s: the copy: %v %v", change, fi, err)
		}
	}
}

func TestReadTreeCap(t *testing.T) {
	src := startAt(t, "*")
	if _, err := readTreeWith(t, src, "/", 0); code(err) != codes.InvalidArgument {
		t.Fatalf("no cap: %v", err)
	}

	sparse := filepath.Join(homeOf(src), "sparse", "huge")
	put(t, sparse, "", 0o644)
	if err := os.Truncate(sparse, 10<<40); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := readTreeWith(t, src, "/home/user/sparse", 1<<20); code(err) != codes.ResourceExhausted || !strings.Contains(message(err), "1048576") {
		t.Fatalf("a sparse file: %v", err)
	}
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("the sparse file took %v", d)
	}

	big := filepath.Join(homeOf(src), "big")
	put(t, filepath.Join(big, "a"), string(bytes.Repeat([]byte{1}, 600<<10)), 0o644)
	put(t, filepath.Join(big, "b"), string(bytes.Repeat([]byte{2}, 600<<10)), 0o644)
	got, err := readTreeWith(t, src, "/home/user/big", 1<<20)
	if code(err) != codes.ResourceExhausted {
		t.Fatalf("over the cap: %v", err)
	}
	if len(got) < 600<<10 {
		t.Fatalf("the first file was not streamed before the cap: %d bytes", len(got))
	}
	if _, err := readTreeWith(t, src, "/home/user/big", 2<<20); err != nil {
		t.Fatalf("under the cap: %v", err)
	}

	many := filepath.Join(homeOf(src), "many")
	if err := os.MkdirAll(many, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		put(t, filepath.Join(many, fmt.Sprint(i)), "", 0o644)
	}
	if _, err := readTreeWith(t, src, "/home/user/many", 1000*512); code(err) != codes.ResourceExhausted {
		t.Fatalf("many empty files: %v", err)
	}
}

func TestWriteTreeCap(t *testing.T) {
	dst := startAt(t, "*")
	one := tarOf(&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	if _, err := writeTreeWith(t, dst, &svcv1.WriteTreeHeader{Path: "/home/user/zero"}, one); code(err) != codes.InvalidArgument {
		t.Fatalf("no cap: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(homeOf(dst), "zero")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused stream wrote: %v", err)
	}
	big := tarOf(&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Size: 600 << 10},
		&tar.Header{Name: "b", Typeflag: tar.TypeReg, Mode: 0o644, Size: 600 << 10})
	if _, err := writeTreeWith(t, dst, &svcv1.WriteTreeHeader{Path: "/home/user/big", MaxBytes: 1 << 20}, big); code(err) != codes.ResourceExhausted || !strings.Contains(message(err), "1048576") {
		t.Fatalf("over the cap: %v", err)
	}
	if _, err := writeTreeWith(t, dst, &svcv1.WriteTreeHeader{Path: "/home/user/big", MaxBytes: 2 << 20}, big); err != nil {
		t.Fatalf("under the cap: %v", err)
	}
	if _, err := writeTree(t, dst, "/home/user/cut", nil, big[:700<<10]); err == nil || !strings.HasPrefix(message(err), "tar: ") {
		t.Fatalf("a stream that was cut: %v", err)
	}
}

func TestWriteTreeRequireEmpty(t *testing.T) {
	skel := t.TempDir()
	put(t, filepath.Join(skel, ".bashrc"), "bashrc\n", 0o644)
	put(t, filepath.Join(skel, ".profile"), "profile\n", 0o644)
	put(t, filepath.Join(skel, ".config", "x"), "x", 0o644)
	stream := tarOf(&tar.Header{Name: "new", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	try := func(t *testing.T, setup func(home string)) (*fixture, error) {
		t.Helper()
		dst := startWith(t, "*", func(c *Config) { c.Skel = skel })
		if setup != nil {
			setup(homeOf(dst))
		}
		_, err := writeTreeWith(t, dst, &svcv1.WriteTreeHeader{Path: "/home/user", MaxBytes: testCap, RequireEmpty: true}, stream)
		return dst, err
	}
	image := func(home string) {
		put(t, filepath.Join(home, ".bashrc"), "bashrc\n", 0o644)
		put(t, filepath.Join(home, ".profile"), "profile\n", 0o600)
		for _, d := range []string{"workspace", ".paddock/sessions", ".paddock/memory", ".cache"} {
			if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	for name, setup := range map[string]func(string){"no home": nil, "a cloud image": image} {
		dst, err := try(t, setup)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(homeOf(dst), "new")); err != nil {
			t.Fatalf("%s: the stream was not written: %v", name, err)
		}
	}

	for _, c := range []struct {
		name, path string
		setup      func(home string)
	}{
		{"a file in a directory", "workspace/notes.md", func(h string) { put(t, filepath.Join(h, "workspace", "notes.md"), "n", 0o644) }},
		{"an empty file in a directory", ".paddock/sessions/ses_x", func(h string) { put(t, filepath.Join(h, ".paddock", "sessions", "ses_x"), "", 0o644) }},
		{"a changed skeleton file", ".bashrc", func(h string) { put(t, filepath.Join(h, ".bashrc"), "bashrc\nexport X=1\n", 0o644) }},
		{"a file not in the skeleton", "data.txt", func(h string) { put(t, filepath.Join(h, "data.txt"), "", 0o644) }},
		{"a nested skeleton file", ".config/x", func(h string) { put(t, filepath.Join(h, ".config", "x"), "x", 0o644) }},
		{"a link", "link", func(h string) {
			if err := os.Symlink(".bashrc", filepath.Join(h, "link")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		dst, err := try(t, func(h string) {
			image(h)
			c.setup(h)
		})
		if code(err) != codes.FailedPrecondition || !strings.Contains(message(err), c.path) {
			t.Errorf("%s: %v", c.name, err)
		}
		if _, err := os.Lstat(filepath.Join(homeOf(dst), "new")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the stream was written: %v", c.name, err)
		}
	}
}
