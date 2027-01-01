// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestMemoryFileAddsTheIndexAfterTheInstructions(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte("- [People](people.md) — who is who"), 0o644); err != nil {
		t.Fatal(err)
	}
	const about = "# Paddock\n\nBe brief.\n"
	withIndex := about + "\n## ~/.paddock/memory/MEMORY.md\n\n- [People](people.md) — who is who\n"
	off := map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}
	for i, c := range []struct {
		h             harnesses.Harness
		env           map[string]string
		name, content string
	}{
		{harnesses.ClaudeCode, nil, "CLAUDE.md", about},
		{harnesses.ClaudeCode, off, "CLAUDE.md", withIndex},
		{harnesses.Codex, nil, "AGENTS.md", withIndex},
		{harnesses.Codex, off, "AGENTS.md", withIndex},
		{harnesses.Pi, nil, "AGENTS.md", withIndex},
		{harnesses.Native, nil, "AGENTS.md", withIndex},
	} {
		home := filepath.Join(home, strconv.Itoa(i))
		if err := os.Mkdir(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeMemory(about, dir, c.h, c.env, home); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(home, c.name)); err != nil || string(got) != c.content {
			t.Errorf("%s with %v: %s is %q, %v; want %q", c.h, c.env, c.name, got, err, c.content)
		}
	}
	if got := memoryFile(about, t.TempDir(), harnesses.Codex, nil); string(got) != about {
		t.Errorf("without an index the file is %q", got)
	}
}

func TestMemoryFileCapsTheIndex(t *testing.T) {
	dir := t.TempDir()
	index := strings.Repeat("a", maxMemoryIndexBytes) + "TAIL"
	if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	got := memoryFile("p\n", dir, harnesses.Codex, nil)
	_, inlined, _ := strings.Cut(string(got), indexHeading+"\n\n")
	if inlined != strings.Repeat("a", 32<<10)+"\n" {
		t.Fatalf("inlined %d bytes, want the first 32 KiB of MEMORY.md", len(inlined))
	}
}

func TestMemoryFileCutsTheIndexAtALineOrACharacter(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	full := strings.Repeat(line, maxMemoryIndexBytes/len(line))
	for name, c := range map[string]struct{ index, want string }{
		"exactly the limit":     {strings.Repeat("b", maxMemoryIndexBytes-1) + "\n", strings.Repeat("b", maxMemoryIndexBytes-1) + "\n"},
		"a line over the limit": {full + line + line, full},
		"one long line":         {strings.Repeat("a", maxMemoryIndexBytes-1) + "é and more", strings.Repeat("a", maxMemoryIndexBytes-1) + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte(c.index), 0o644); err != nil {
				t.Fatal(err)
			}
			got := memoryFile("p\n", dir, harnesses.Codex, nil)
			_, inlined, _ := strings.Cut(string(got), indexHeading+"\n\n")
			if inlined != c.want {
				t.Fatalf("inlined %d bytes ending %q, want %d bytes", len(inlined), inlined[max(0, len(inlined)-20):], len(c.want))
			}
			if !utf8.ValidString(inlined) {
				t.Fatal("the index was cut inside a UTF-8 character")
			}
		})
	}
}

func TestMemoryFileLeavesOutAMEMORYmdItCannotRead(t *testing.T) {
	for name, create := range map[string]func(string) error{
		"directory": func(p string) error { return os.Mkdir(p, 0o755) },
		"fifo":      func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"dangling link": func(p string) error {
			return os.Symlink(filepath.Join(filepath.Dir(p), "gone"), p)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := create(filepath.Join(dir, "MEMORY.md")); err != nil {
				t.Fatal(err)
			}
			if got := memoryFile("p\n", dir, harnesses.Codex, nil); string(got) != "p\n" {
				t.Fatalf("file is %q", got)
			}
		})
	}
}

func TestOneCodePathWritesTheMemoryFile(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var callers []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "MemoryFile" {
				callers = append(callers, fset.Position(n.Pos()).String())
			}
			return true
		})
	}
	if len(callers) != 1 || !strings.HasPrefix(callers[0], "memory.go:") {
		t.Fatalf("harnesses.MemoryFile is used at %v, want only in memory.go", callers)
	}
}

func TestRunWritesTheMemoryFileIntoEverySessionHome(t *testing.T) {
	e := newDirectoryEnv(t)
	if err := os.WriteFile(filepath.Join(e.paths.Memory(), "MEMORY.md"), []byte("- the user likes Go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	about := agentdir.Prompt(true) + "\nBe brief.\n"
	index := "\n## ~/.paddock/memory/MEMORY.md\n\n- the user likes Go\n"
	type file struct{ harness, name, content string }
	files := map[string]file{"ses_1": {"claude-code", "CLAUDE.md", about}, "ses_2": {"codex", "AGENTS.md", about + index},
		"ses_3": {"pi", "AGENTS.md", about + index}, "ses_4": {"native", "AGENTS.md", about + index}}
	for id, f := range files {
		e.gw.OpenHarnessSession(id, f.harness, "")
		e.gw.SetSessionSettings(id, &corev1.Config{Model: proto.String("m"), PermissionMode: proto.String("bypass")})
		e.gw.UserText(id, "hello")
	}
	e.gw.Wait(func() bool { return len(e.launches()) == len(files) })
	for _, l := range e.launches() {
		f := files[filepath.Base(l.Home)]
		if got, err := os.ReadFile(filepath.Join(l.Home, f.name)); err != nil || string(got) != f.content {
			t.Errorf("%s: %s is %q, %v; want %q", f.harness, f.name, got, err, f.content)
		}
	}
	for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
		if _, err := os.Stat(filepath.Join(e.paths.Workspace(), name)); !os.IsNotExist(err) {
			t.Errorf("%s reached the workspace: %v", name, err)
		}
	}
}

func TestRunReadsTheIndexAtEachOpen(t *testing.T) {
	e := newRunEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	for i, id := range []string{"ses_1", "ses_2"} {
		index := "- " + id + "\n"
		if err := os.WriteFile(filepath.Join(e.paths.Memory(), "MEMORY.md"), []byte(index), 0o644); err != nil {
			t.Fatal(err)
		}
		e.gw.OpenHarnessSession(id, "codex", "")
		e.gw.UserText(id, "hello")
		e.gw.Wait(func() bool { return len(e.launches()) == i+1 })
		got, err := os.ReadFile(filepath.Join(e.launches()[i].Home, "AGENTS.md"))
		if err != nil || !strings.HasSuffix(string(got), "\n\n"+index) {
			t.Errorf("%s: AGENTS.md is %q, %v", id, got, err)
		}
	}
}

func TestRunWritesTheMemoryFileAsTheUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	e := newRunEnv(t)
	os.Chmod(filepath.Dir(e.paths.Root), 0o755)
	os.Chmod(e.paths.Root, 0o755)
	home := e.paths.UserHome()
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(home, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	e.user = &account.User{UID: 65534, GID: 65534, Name: "nobody", Home: home, Switch: true}
	secret := filepath.Join(e.paths.Root, "secret")
	if err := os.WriteFile(secret, []byte("root only"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	if err := os.Symlink(secret, filepath.Join(e.paths.Memory(), "MEMORY.md")); err != nil {
		t.Fatal(err)
	}
	e.gw.OpenHarnessSession("ses_1", "codex", "")
	e.gw.UserText("ses_1", "hello")
	e.gw.Wait(func() bool { return len(e.launches()) == 1 })
	file := filepath.Join(e.launches()[0].Home, "AGENTS.md")
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != agentdir.Prompt(true) {
		t.Fatalf("AGENTS.md is %q", got)
	}
	for _, p := range []string{e.paths.Memory(), file} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if uid := fi.Sys().(*syscall.Stat_t).Uid; uid != 65534 {
			t.Errorf("%s is owned by %d, not the user", p, uid)
		}
	}
}
