// SPDX-License-Identifier: Apache-2.0

package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"go.paddockai.dev/harness/core"
)

func call(t *testing.T, s core.Tools, name, args string) (string, error) {
	t.Helper()
	if name != "Bash" {
		return s.Run(t.Context(), name, json.RawMessage(args))
	}
	shell, err := s.StartShell(t.Context(), json.RawMessage(args), false)
	if err != nil {
		return "", err
	}
	out, _, err := shell.Result()
	return out, err
}

func run(t *testing.T, s core.Tools, name, args string) string {
	t.Helper()
	out, err := call(t, s, name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func reject(t *testing.T, s core.Tools, name, args string) {
	t.Helper()
	if _, err := call(t, s, name, args); err == nil {
		t.Fatalf("%s accepted %s", name, args)
	}
}

func TestDefinitions(t *testing.T) {
	var names []string
	for _, d := range New(t.TempDir(), nil).Definitions(false) {
		var schema struct {
			Type                 string
			Properties           map[string]map[string]string
			Required             []string
			AdditionalProperties *bool
		}
		if err := json.Unmarshal(d.Parameters, &schema); err != nil || d.Description == "" || schema.Type != "object" || len(schema.Required) == 0 || schema.AdditionalProperties == nil || *schema.AdditionalProperties {
			t.Fatalf("bad function definition: %+v", d)
		}
		for _, key := range schema.Required {
			if schema.Properties[key] == nil {
				t.Fatalf("%s missing property %q", d.Name, key)
			}
		}
		if d.Name == "Bash" && (schema.Properties["run_in_background"]["type"] != "boolean" || slices.Contains(schema.Required, "run_in_background")) {
			t.Fatalf("Bash must offer optional background execution: %+v", d)
		}
		names = append(names, d.Name)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "Bash,Edit,Glob,Grep,Read,Write" {
		t.Fatal(names)
	}
}

func TestReadWriteEdit(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	run(t, set, "Write", `{"file_path":"dir/a", "content":"one\ntwo\ntwo\n"}`)
	reject(t, set, "Edit", `{"file_path":"dir/a", "old_string":"one", "new_string":"x"}`)
	reject(t, set, "Read", `{"file_path":"dir/a", "limit":-1}`)
	out := run(t, set, "Read", `{"file_path":"dir/a", "offset":2, "limit":1}`)
	if strings.Contains(out, "one") || strings.Count(out, "two") != 1 || !strings.Contains(out, "2") {
		t.Fatalf("read range: %q", out)
	}
	reject(t, set, "Edit", `{"file_path":"dir/a", "old_string":"missing", "new_string":"x"}`)
	reject(t, set, "Edit", `{"file_path":"dir/a", "old_string":"two", "new_string":"x"}`)
	run(t, set, "Edit", `{"file_path":"dir/a", "old_string":"two", "new_string":"x", "replace_all":true}`)
	if b, err := os.ReadFile(filepath.Join(dir, "dir/a")); err != nil || string(b) != "one\nx\nx\n" {
		t.Fatalf("edited file: %q, %v", b, err)
	}
	run(t, set, "Read", `{"file_path":"dir/a"}`)
	reject(t, set, "Write", `{"file_path":"dir/a"}`)
	reject(t, set, "Write", `{"file_path":"dir/a", "content":null}`)
	run(t, set, "Write", `{"file_path":"dir/a", "content":""}`)
	if b, err := os.ReadFile(filepath.Join(dir, "dir/a")); err != nil || len(b) != 0 {
		t.Fatalf("empty file: %q, %v", b, err)
	}
}

func TestExistingFileRequiresCurrentRead(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	const edit = `{"file_path":"f", "old_string":"keep", "new_string":""}`
	const write = `{"file_path":"f", "content":"new"}`
	for _, text := range []string{"keep A", "keep B"} {
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
		reject(t, set, "Edit", edit)
		reject(t, set, "Write", write)
		if !strings.Contains(run(t, set, "Read", `{"file_path":"f"}`), text) {
			t.Fatal("file changed after rejected modification")
		}
	}
	run(t, set, "Edit", edit)
	if b, err := os.ReadFile(filepath.Join(dir, "f")); err != nil || string(b) != " B" {
		t.Fatalf("deletion: %q, %v", b, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "f")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatal("lost executable bit")
	}
}

func TestFileReadsBelongToOneThread(t *testing.T) {
	dir := t.TempDir()
	main := New(dir, nil)
	child, sibling := main.NewThread(), main.NewThread()
	const read = `{"file_path":"f"}`
	const edit = `{"file_path":"f","old_string":"one","new_string":"two"}`
	const write = `{"file_path":"f","content":"three"}`
	run(t, main, "Write", `{"file_path":"f","content":"one"}`)
	run(t, child, "Read", read)
	reject(t, main, "Edit", edit)
	reject(t, sibling, "Write", write)
	run(t, main, "Read", read)
	run(t, child, "Edit", edit)
	reject(t, main, "Write", write)
	run(t, main, "Write", `{"file_path":"g","content":"one"}`)
	run(t, main, "Read", `{"file_path":"g"}`)
	reject(t, child, "Edit", `{"file_path":"g","old_string":"one","new_string":"two"}`)
	run(t, child, "Write", write)
}

func TestConcurrentThreadWritesRequireFreshRead(t *testing.T) {
	dir := t.TempDir()
	first := New(dir, nil)
	second := first.NewThread()
	run(t, first, "Write", `{"file_path":"f","content":"start"}`)
	run(t, first, "Read", `{"file_path":"f"}`)
	run(t, second, "Read", `{"file_path":"f"}`)
	start := make(chan struct{})
	done := make(chan error, 2)
	for set, text := range map[core.Tools]string{first: "first", second: "second"} {
		go func() {
			<-start
			_, err := set.Run(t.Context(), "Write", json.RawMessage(`{"file_path":"f","content":"`+text+`"}`))
			done <- err
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a != nil {
		a, b = b, a
	}
	if a != nil || b == nil || !strings.Contains(b.Error(), "use Read first") {
		t.Fatalf("expected one success and one stale read, got %v and %v", a, b)
	}
}

func TestAtomicEditThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	if err := os.WriteFile(filepath.Join(dir, "target"), []byte("original"), 0o751); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(dir, "target"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "target"), filepath.Join(dir, "snapshot")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	run(t, set, "Read", `{"file_path":"target"}`)
	run(t, set, "Edit", `{"file_path":"alias", "old_string":"original", "new_string":"new"}`)
	if link, err := os.Readlink(filepath.Join(dir, "alias")); err != nil || link != "target" {
		t.Fatalf("replaced symlink: %q, %v", link, err)
	}
	if after, err := os.Stat(filepath.Join(dir, "target")); err != nil || after.Mode() != before.Mode() {
		t.Fatalf("permissions changed: %v, %v", after, err)
	}
	for path, want := range map[string]string{"target": "new", "snapshot": "original"} {
		if b, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(b) != want {
			t.Fatalf("%s: %q, %v", path, b, err)
		}
	}
}

func TestWriteRefusesDanglingLink(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	if err := os.Symlink("missing", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	reject(t, set, "Write", `{"file_path":"alias", "content":"new"}`)
	if link, err := os.Readlink(filepath.Join(dir, "alias")); err != nil || link != "missing" {
		t.Fatalf("replaced dangling link: %q, %v", link, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created missing target")
	}
}

func TestFailedPublishKeepsConcurrentFile(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	run(t, set, "Write", `{"file_path":"target", "content":"original"}`)
	before, err := os.Stat(filepath.Join(dir, "target"))
	if err != nil {
		t.Fatal(err)
	}
	run(t, set, "Write", `{"file_path":"other", "content":"concurrent"}`)
	if err := os.Rename(filepath.Join(dir, "other"), filepath.Join(dir, "target")); err != nil {
		t.Fatal(err)
	}
	for _, previous := range []os.FileInfo{nil, before} {
		if _, err := set.save(filepath.Join(dir, "target"), previous, "new"); err == nil {
			t.Fatal("overwrote a concurrently created or replaced file")
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "target")); err != nil || string(b) != "concurrent" {
		t.Fatalf("concurrent file: %q, %v", b, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("temporary file left behind: %v, %v", files, err)
	}
}

func TestGrepAndGlob(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	run(t, set, "Write", `{"file_path":"src/a.go", "content":"first\n-flag 22\n"}`)
	run(t, set, "Write", `{"file_path":"src/sub/b.go", "content":"-flag x"}`)
	run(t, set, "Write", `{"file_path":"src/sub/c.txt", "content":"other"}`)
	out := run(t, set, "Grep", `{"path":"src", "pattern":"^-flag [0-9]+"}`)
	if !strings.Contains(out, "a.go:2:-flag 22") || strings.Contains(out, "b.go") {
		t.Fatalf("grep: %q", out)
	}
	out = run(t, set, "Glob", `{"path":"src", "pattern":"**/*.go"}`)
	if !strings.Contains(out, "a.go") || !strings.Contains(out, "sub/b.go") || strings.Contains(out, "c.txt") {
		t.Fatalf("glob: %q", out)
	}
	reject(t, set, "Grep", `{"pattern":"["}`)
	reject(t, set, "Glob", `{"pattern":"["}`)
}

func TestThreadWorkspaceAndEnvironment(t *testing.T) {
	for _, value := range []string{"first", "second"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			env := []string{"TOOL_TEST=" + value}
			parent := New(dir, env)
			env[0] = "TOOL_TEST=changed"
			child := parent.NewThread()
			run(t, child, "Bash", `{"command":"printf '%s' \"$TOOL_TEST\" > result.txt"}`)
			if out := run(t, parent, "Grep", `{"pattern":"."}`); out != "result.txt:1:"+value+"\n" {
				t.Fatalf("grep: %q", out)
			}
			if out := run(t, child, "Glob", `{"pattern":"*.txt"}`); out != "result.txt\n" {
				t.Fatalf("glob: %q", out)
			}
			args, err := json.Marshal(map[string]string{"file_path": filepath.Join(dir, "result.txt")})
			if err != nil {
				t.Fatal(err)
			}
			if out := run(t, child, "Read", string(args)); out != "1\t"+value {
				t.Fatalf("read: %q", out)
			}
			run(t, child, "Write", `{"file_path":"result.txt","content":"done"}`)
			if out := run(t, parent, "Read", `{"file_path":"result.txt"}`); out != "1\tdone" {
				t.Fatalf("read after write: %q", out)
			}
		})
	}
}

func TestLongLine(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	if err := os.WriteFile(filepath.Join(dir, "long"), []byte(strings.Repeat("€", maxOutput)), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]string{"Read": `{"file_path":"long"}`, "Grep": `{"pattern":".", "path":"long"}`} {
		out := run(t, set, name, args)
		if !strings.Contains(out, "truncated") || len(out) > maxOutput || !utf8.ValidString(out) {
			t.Fatalf("%s: invalid or unbounded result (%d bytes)", name, len(out))
		}
	}
}

func TestBash(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, []string{"TOOL_TEST=from session"})
	out := run(t, set, "Bash", `{"command":"printf '%s' \"$TOOL_TEST\" > here; printf stdout; printf stderr >&2"}`)
	if b, err := os.ReadFile(filepath.Join(dir, "here")); err != nil || string(b) != "from session" || out != "stdoutstderr" {
		t.Fatalf("bash: file %q, output %q, %v", b, out, err)
	}
	out, err := call(t, set, "Bash", `{"command":"printf problem >&2; exit 7"}`)
	if err == nil || !strings.Contains(err.Error(), "7") || !strings.Contains(out, "problem") {
		t.Fatalf("exit: %q, %v", out, err)
	}
	out = run(t, set, "Bash", `{"command":"printf '%200000s' x"}`)
	if len(out) >= 200000 || !strings.Contains(out, "truncated") || !utf8.ValidString(out) {
		t.Fatalf("output not bounded: %d bytes", len(out))
	}
}

func TestBashTimeoutKillsGroup(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	for limit := 100; ; limit *= 2 {
		out, err := call(t, set, "Bash", fmt.Sprintf(`{"command":"%s wait", "timeout":%d}`, outlives, limit))
		if out == "" && limit < 60_000 {
			continue // the shell was not there yet
		}
		if out != "started" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout: %q, %v", out, err)
		}
		break
	}
	released(t, dir)
}

func TestInvalidAndCanceledCalls(t *testing.T) {
	unset := New("", nil)
	reject(t, unset, "Glob", `{"pattern":"*.go"}`)
	reject(t, unset, "Bash", `{"command":"true"}`)
	dir := t.TempDir()
	set := New(dir, nil)
	reject(t, set, "unknown", `{}`)
	reject(t, set, "Write", `{"file_path":"bad", "content":"x\u0000"}`)
	reject(t, set, "Bash", `{"command":"touch bad", "env":{"UNTRUSTED":"x"}}`)
	reject(t, set, "Bash", `{"command":"touch bad", "timeout":-1}`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := set.Run(ctx, "Write", json.RawMessage(`{"file_path":"bad", "content":"x"}`)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bad")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad call produced side effects")
	}
}
