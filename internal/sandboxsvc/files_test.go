// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const workspace = "/home/user/workspace"

// startFiles starts a service whose workspace has files and all kinds of links, and gives the workspace on the machine.
func startFiles(t *testing.T) (f *fixture, ws string) {
	t.Helper()
	f = startAt(t, "*")
	ws = filepath.Join(f.dir, workspace)
	put(t, filepath.Join(ws, "a.txt"), "alpha", 0o644)
	put(t, filepath.Join(ws, "src", "main.go"), "package main\n", 0o644)
	put(t, filepath.Join(f.dir, "etc", "hosts"), "127.0.0.1 localhost\n", 0o644)
	for name, target := range map[string]string{
		"rel-link": "a.txt", "dir-link": "src", "dangling": "missing", "up-link": "../../../etc/hosts", "loop-a": "loop-b", "loop-b": "loop-a",
	} {
		symlink(t, target, filepath.Join(ws, name))
	}
	return f, ws
}

func symlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) list(r *svcv1.ListEntriesRequest) ([]*svcv1.FileEntry, bool, error) {
	l, err := f.c.ListEntries(f.ctx, r)
	return l.GetEntries(), l.GetMore(), err
}

func (f *fixture) read(p string) (string, *svcv1.FileEntry, error) {
	r, err := f.c.ReadFile(f.ctx, &svcv1.ReadFileRequest{Path: p})
	if err != nil {
		return "", nil, err
	}
	var text strings.Builder
	var entry *svcv1.FileEntry
	for {
		c, err := r.Recv()
		if errors.Is(err, io.EOF) {
			return text.String(), entry, nil
		}
		if err != nil {
			return "", nil, err
		}
		if entry == nil {
			entry = c.GetEntry()
		}
		text.Write(c.GetData())
	}
}

func (f *fixture) write(p, text string) error {
	w, err := f.c.WriteFile(f.ctx)
	if err != nil {
		return err
	}
	w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{Path: p}}})
	w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte(text)}})
	_, err = w.CloseAndRecv()
	return err
}

func (f *fixture) remove(p string) error {
	_, err := f.c.DeletePath(f.ctx, &svcv1.DeletePathRequest{Path: p})
	return err
}

func paths(entries []*svcv1.FileEntry, under string) string {
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimPrefix(e.GetPath(), under+"/"))
	}
	return strings.Join(out, ",")
}

func TestListOneLevelWithSymlinks(t *testing.T) {
	f, _ := startFiles(t)
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: workspace})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(entries, workspace); got != "a.txt,dangling,dir-link,loop-a,loop-b,rel-link,src,up-link" {
		t.Fatalf("order %v", got)
	}
	got := map[string]*svcv1.FileEntry{}
	for _, e := range entries {
		got[e.GetName()] = e
	}
	if e := got["a.txt"]; e.Type != "file" || e.Size != 5 || e.Mode != 0o644 || e.Target != nil || e.TargetType != nil {
		t.Fatalf("file %+v", e)
	}
	if e := got["src"]; e.Type != "directory" || e.Size != 0 {
		t.Fatalf("dir %+v", e)
	}
	if e := got["rel-link"]; e.Type != "symlink" || e.GetTarget() != "a.txt" || e.GetTargetType() != "file" || e.Size != 5 {
		t.Fatalf("link to a file %+v", e)
	}
	if e := got["dir-link"]; e.Type != "symlink" || e.GetTargetType() != "directory" || e.Size != 0 {
		t.Fatalf("link to a directory %+v", e)
	}
	if e := got["dangling"]; e.Type != "symlink" || e.GetTarget() != "missing" || e.TargetType != nil {
		t.Fatalf("dangling %+v", e)
	}
	if e := got["loop-a"]; e.Type != "symlink" || e.TargetType != nil {
		t.Fatalf("loop %+v", e)
	}
	if e := got["up-link"]; e.GetTargetType() != "file" || e.GetTarget() != "../../../etc/hosts" {
		t.Fatalf("link up inside the computer %+v", e)
	}
}

func TestRecursiveListNeverDescendsThroughSymlinks(t *testing.T) {
	f, ws := startFiles(t)
	symlink(t, "..", filepath.Join(ws, "src", "parent"))
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: workspace, Depth: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	const want = "a.txt,dangling,dir-link,loop-a,loop-b,rel-link,src,src/main.go,src/parent,up-link"
	if got := paths(entries, workspace); got != want {
		t.Fatalf("recursive %v", got)
	}
	var paged []*svcv1.FileEntry
	for after, more := "", true; more; after = paged[len(paged)-1].GetPath() {
		var page []*svcv1.FileEntry
		if page, more, err = f.list(&svcv1.ListEntriesRequest{Path: workspace, Depth: 1 << 16, After: after, Limit: 3}); err != nil {
			t.Fatal(err)
		}
		paged = append(paged, page...)
	}
	if got := paths(paged, workspace); got != want {
		t.Fatalf("paged %v", got)
	}
	if _, more, err := f.list(&svcv1.ListEntriesRequest{Path: workspace, Depth: 1 << 16, Limit: 10}); err != nil || more {
		t.Fatalf("at the limit = %v, more %v", err, more)
	}
}

func TestListPagesInPathOrderAcrossSiblingsThatSortBetweenADirectoryAndItsChildren(t *testing.T) {
	f, ws := startFiles(t)
	for _, d := range []string{"a/b", "a-c"} {
		if err := os.MkdirAll(filepath.Join(ws, "p", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const p = workspace + "/p"
	all, more, err := f.list(&svcv1.ListEntriesRequest{Path: p, Depth: 1 << 16})
	if err != nil || more || paths(all, p) != "a,a-c,a/b" {
		t.Fatalf("list = %v, more %v, %v", all, more, err)
	}
	page, more, err := f.list(&svcv1.ListEntriesRequest{Path: p, Depth: 1 << 16, After: p + "/a-c", Limit: 1})
	if err != nil || more || paths(page, p) != "a/b" {
		t.Fatalf("after a-c = %+v, more %v, %v", page, more, err)
	}
}

func TestListThroughALinkedDirectoryKeepsTheRequestedPath(t *testing.T) {
	f, _ := startFiles(t)
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: workspace + "/dir-link"})
	if err != nil || len(entries) != 1 || entries[0].GetPath() != workspace+"/dir-link/main.go" {
		t.Fatalf("entries %+v, %v", entries, err)
	}
}

func TestReadFollowsSymlinks(t *testing.T) {
	f, _ := startFiles(t)
	text, e, err := f.read(workspace + "/rel-link")
	if err != nil || text != "alpha" || e.GetType() != "file" || e.GetSize() != 5 || e.GetPath() != workspace+"/rel-link" {
		t.Fatalf("read %q entry %+v, %v", text, e, err)
	}
}

func TestAWriteGoesWhereALinkLeads(t *testing.T) {
	f, ws := startFiles(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "deep", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, "../made", filepath.Join(ws, "deep", "dir", "up"))
	symlink(t, "deep/dir", filepath.Join(ws, "short"))
	symlink(t, "missing/../again", filepath.Join(ws, "again"))
	symlink(t, filepath.Join(outside, "new"), filepath.Join(ws, "dangling-out"))
	for name, file := range map[string]string{
		"rel-link": "a.txt", "dangling": "missing", "dir-link/x": "src/x", "short/up": "deep/made", "new/deep/f.txt": "new/deep/f.txt",
	} {
		if err := f.write(workspace+"/"+name, "through "+name); err != nil {
			t.Fatalf("write %s = %v", name, err)
		}
		if b, err := os.ReadFile(filepath.Join(ws, file)); err != nil || string(b) != "through "+name {
			t.Errorf("%s = %q, %v", file, b, err)
		}
	}
	for name, want := range map[string]codes.Code{"dangling-out": codes.PermissionDenied, "loop-a": codes.NotFound, "again": codes.NotFound} {
		if err := f.write(workspace+"/"+name, "x"); code(err) != want {
			t.Errorf("write %s = %v, want %v", name, err, want)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("a write escaped the root: %v", entries)
	}
}

func TestAWrittenFileIsWholeAndReadableByAll(t *testing.T) {
	f, ws := startFiles(t)
	put(t, filepath.Join(ws, "run.sh"), "a much longer text than the new one", 0o700)
	if err := f.write(workspace+"/run.sh", "short"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(ws, "run.sh"))
	if err != nil || fi.Size() != 5 || fi.Mode() != 0o644 {
		t.Fatalf("the written file: %v, %v", fi, err)
	}
}

// TestAFileThatIsWrittenWhole has two streams write one file at once, beside what a process that was killed had begun.
func TestAFileThatIsWrittenWhole(t *testing.T) {
	f, ws := startFiles(t)
	beside := filepath.Join(ws, "files")
	path, file := workspace+"/files/msg_1/a.txt", filepath.Join(beside, "msg_1", "a.txt")
	names := func(dir string) (out []string) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	begin := func(ctx context.Context, p, text string) grpc.ClientStreamingClient[svcv1.WriteFileRequest, svcv1.WriteFileResponse] {
		t.Helper()
		before := names(beside)
		w, err := f.c.WriteFile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{Path: p, Whole: true}}})
		w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte(text)}})
		waitUntil(t, func() bool {
			return slices.ContainsFunc(names(beside), func(n string) bool { return !slices.Contains(before, n) })
		})
		return w
	}
	put(t, filepath.Join(beside, "msg_1", "dir", "x"), "x", 0o600)
	put(t, filepath.Join(beside, ".msg_2-KILLED-7"), "half", 0o600)
	broken, cut := context.WithCancel(f.ctx)
	defer cut()
	begin(broken, path, "one")
	second := begin(f.ctx, path, "two")
	if got := names(filepath.Join(beside, "msg_1")); !slices.Equal(got, []string{"dir"}) {
		t.Fatalf("while the file is written its directory has %v", got)
	}
	if _, err := second.CloseAndRecv(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(file)
	if b, _ := os.ReadFile(file); err != nil || string(b) != "two" || fi.Mode() != 0o644 {
		t.Fatalf("the file is %q, %v, %v", b, fi, err)
	}
	cut()
	waitUntil(t, func() bool { return len(names(beside)) == 2 })
	if b, _ := os.ReadFile(file); string(b) != "two" {
		t.Fatalf("a stream that broke off left %q", b)
	}

	put(t, filepath.Join(beside, ".msg_1-KILLED-7"), "half", 0o600)
	running := begin(f.ctx, path, "three")
	put(t, filepath.Join(beside, ".msg_1-KILLED-8"), "half", 0o600)
	last := begin(f.ctx, path, "four")
	if got := names(beside); len(got) != 4 || slices.ContainsFunc(got, func(n string) bool { return strings.HasPrefix(n, ".msg_1-KILLED") }) {
		t.Fatalf("with two streams there are %v", got)
	}
	for w, text := range map[grpc.ClientStreamingClient[svcv1.WriteFileRequest, svcv1.WriteFileResponse]]string{running: "three", last: "four"} {
		if _, err := w.CloseAndRecv(); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(file); string(b) != text {
			t.Fatalf("the file is %q, want %q", b, text)
		}
	}
	w := begin(f.ctx, workspace+"/files/msg_1/dir", "x")
	if _, err := w.CloseAndRecv(); code(err) != codes.FailedPrecondition || message(err) != workspace+"/files/msg_1/dir: directory" {
		t.Fatalf("a file in the place of a directory: %v", err)
	}
	if got := names(beside); !slices.Equal(got, []string{".msg_2-KILLED-7", "msg_1"}) {
		t.Fatalf("at the end there are %v", got)
	}
}

// What is wrong with a path reaches the app as the code and, except for "not found", as the text.
func TestWhatIsWrongWithAPath(t *testing.T) {
	f, ws := startFiles(t)
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	sock, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(sock) })
	if err := syscall.Bind(sock, &syscall.SockaddrUnix{Name: filepath.Join(ws, "sock")}); err != nil {
		t.Fatal(err)
	}
	list := func(p string) error {
		_, _, err := f.list(&svcv1.ListEntriesRequest{Path: p})
		return err
	}
	read := func(p string) error {
		_, _, err := f.read(p)
		return err
	}
	write := func(p string) error { return f.write(p, "x") }
	long := workspace + "/" + strings.Repeat("n", 300)
	for _, c := range []struct {
		what string
		do   func(string) error
		path string
		code codes.Code
		text string
	}{
		{"list", list, workspace + "/a.txt", codes.FailedPrecondition, workspace + "/a.txt: not_a_directory"},
		{"list", list, "/nope", codes.NotFound, ""},
		{"list", list, workspace + "/dangling", codes.NotFound, ""},
		{"list", list, "relative", codes.InvalidArgument, "relative: invalid: not absolute"},
		{"list", list, long, codes.InvalidArgument, long + ": invalid: "},
		{"read", read, workspace + "/src", codes.FailedPrecondition, workspace + "/src: directory"},
		{"read", read, workspace + "/dir-link", codes.FailedPrecondition, workspace + "/dir-link: directory"},
		{"read", read, workspace + "/pipe", codes.FailedPrecondition, workspace + "/pipe: not_a_file"},
		{"read", read, workspace + "/sock", codes.FailedPrecondition, workspace + "/sock: not_a_file"},
		{"read", read, workspace + "/dangling", codes.NotFound, ""},
		{"read", read, workspace + "/loop-a", codes.NotFound, ""},
		{"read", read, workspace + "/a.txt/x", codes.NotFound, ""},
		{"write", write, workspace + "/src", codes.FailedPrecondition, workspace + "/src: directory"},
		{"write", write, "/", codes.FailedPrecondition, "/: directory"},
		{"write", write, workspace + "/a.txt/x", codes.NotFound, ""},
		{"remove", f.remove, workspace + "/none", codes.NotFound, ""},
		{"remove", f.remove, workspace + "/none/x", codes.NotFound, ""},
		{"remove", f.remove, "/", codes.PermissionDenied, "/: not_permitted: the root cannot be removed"},
	} {
		done := make(chan error, 1)
		go func() { done <- c.do(c.path) }()
		select {
		case err := <-done:
			if code(err) != c.code || !strings.HasPrefix(message(err), c.text) {
				t.Errorf("%s %s = %v, want %v %q", c.what, c.path, err, c.code, c.text)
			}
		case <-time.After(time.Minute):
			t.Fatalf("%s %s blocked", c.what, c.path)
		}
	}
}

func TestContainmentRefusesEscapes(t *testing.T) {
	f, ws := startFiles(t)
	outside := t.TempDir()
	put(t, filepath.Join(outside, "secret"), "s", 0o644)
	for name, target := range map[string]string{
		"abs-out":   filepath.Join(outside, "secret"),
		"dotdot":    "../../../../../../../../../../../../" + strings.TrimPrefix(outside, "/") + "/secret",
		"dir-out":   outside,
		"abs-in":    filepath.Join(f.dir, "etc/hosts"),
		"etc-hosts": "/etc/hosts",
	} {
		symlink(t, target, filepath.Join(ws, name))
	}
	for _, name := range []string{"abs-out", "dotdot", "etc-hosts"} {
		if _, _, err := f.read(workspace + "/" + name); code(err) != codes.PermissionDenied {
			t.Errorf("read %s = %v", name, err)
		}
	}
	for _, name := range []string{"dir-out", "dir-out/x"} {
		if _, _, err := f.list(&svcv1.ListEntriesRequest{Path: workspace + "/" + name}); code(err) != codes.PermissionDenied {
			t.Errorf("list %s = %v", name, err)
		}
	}
	for _, name := range []string{"abs-out", "dir-out/new", "dir-out/made/new"} {
		if err := f.write(workspace+"/"+name, "x"); code(err) != codes.PermissionDenied {
			t.Errorf("write %s = %v", name, err)
		}
	}
	if err := f.remove(workspace + "/dir-out/secret"); code(err) != codes.PermissionDenied {
		t.Errorf("remove through a link out = %v", err)
	}
	if _, _, err := f.read(workspace + "/abs-in"); err != nil {
		t.Errorf("an absolute link inside the root = %v", err)
	}
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: workspace})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.GetName() {
		case "abs-out", "dotdot", "dir-out", "etc-hosts":
			if e.Type != "symlink" || e.TargetType != nil || e.Target == nil {
				t.Errorf("link out %+v", e)
			}
		case "abs-in":
			if e.GetTargetType() != "file" {
				t.Errorf("link in %+v", e)
			}
		}
	}
	if err := f.remove(workspace + "/dir-out"); err != nil {
		t.Fatalf("remove the link itself = %v", err)
	}
	left, err := os.ReadDir(outside)
	if b, _ := os.ReadFile(filepath.Join(outside, "secret")); err != nil || len(left) != 1 || string(b) != "s" {
		t.Fatalf("outside: %v %q %v", left, b, err)
	}
}

func TestNothingUnderProcIsAFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc is Linux's")
	}
	f := start(t)
	link := filepath.Join(f.dir, "link")
	symlink(t, "/proc/self/environ", link)
	for _, p := range []string{"/proc/self/environ", fmt.Sprintf("/proc/%d/environ", os.Getpid()), link} {
		text, _, err := f.read(p)
		if code(err) != codes.FailedPrecondition || message(err) != p+": not_a_file" {
			t.Errorf("read %s = %d bytes, %v", p, len(text), err)
		}
		if err := f.write(p, "x"); message(err) != p+": not_a_file" {
			t.Errorf("write %s = %v", p, err)
		}
	}
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: "/proc/self"})
	if err != nil || !strings.Contains(paths(entries, ""), "environ") {
		t.Errorf("list /proc/self = %d entries, %v", len(entries), err)
	}
}

func TestPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	f, _ := startFiles(t)
	locked := filepath.Join(f.dir, "root")
	put(t, filepath.Join(locked, "secret"), "s", 0o600)
	put(t, filepath.Join(f.dir, "etc", "shadow"), "s", 0o000)
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, _, err := f.list(&svcv1.ListEntriesRequest{Path: "/root"}); code(err) != codes.PermissionDenied {
		t.Errorf("list unreadable = %v", err)
	}
	for _, p := range []string{"/root/secret", "/etc/shadow"} {
		if _, _, err := f.read(p); code(err) != codes.PermissionDenied {
			t.Errorf("read %s = %v", p, err)
		}
	}
	for _, p := range []string{"/root/new", "/etc/shadow"} {
		if err := f.write(p, "x"); code(err) != codes.PermissionDenied {
			t.Errorf("write %s = %v", p, err)
		}
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := f.remove("/root/secret"); code(err) != codes.PermissionDenied {
		t.Errorf("remove from a directory that cannot be written = %v", err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	entries, _, err := f.list(&svcv1.ListEntriesRequest{Path: "/", Depth: 1 << 16})
	if err != nil || !strings.Contains(paths(entries, ""), ",root,") && !strings.HasSuffix(paths(entries, ""), ",root") {
		t.Fatalf("a recursive list with a directory that it cannot read: %s, %v", paths(entries, ""), err)
	}
}

func TestDotDotStaysAtTheRootOfAMachine(t *testing.T) {
	f := start(t)
	put(t, filepath.Join(f.dir, "f"), "x", 0o644)
	symlink(t, "../../../../../../../../../../.."+f.dir+"/f", filepath.Join(f.dir, "up"))
	if text, _, err := f.read(f.dir + "/up"); err != nil || text != "x" {
		t.Fatalf("a .. past / stays at / = %q, %v", text, err)
	}
}
