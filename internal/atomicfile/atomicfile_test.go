// SPDX-License-Identifier: AGPL-3.0-only

package atomicfile

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b")
	for _, want := range []string{"one", "two"} {
		if err := Write(path, strings.NewReader(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("read %q, %v; want %q", got, err, want)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("left %d files behind", len(entries))
	}
}

func TestSweepRemovesWhatAWriteThatDidNotEndLeft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a")
	if err := Write(path, strings.NewReader("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	left := func(when string, want int) {
		t.Helper()
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
			t.Fatalf("%s there are %v, %v; want %d files", when, entries, err, want)
		}
	}
	r, w := io.Pipe()
	ended := make(chan error)
	go func() { ended <- Write(path, r, 0o600) }()
	if _, err := w.Write([]byte("tw")); err != nil {
		t.Fatal(err)
	}
	left("during a write", 2)
	if err := Sweep(dir); err != nil {
		t.Fatal(err)
	}
	left("after Sweep", 1)
	w.Close()
	if err := <-ended; err == nil {
		t.Error("the write whose file was removed did not fail")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "one" {
		t.Errorf("read %q, %v", got, err)
	}
	if err := Sweep(filepath.Join(dir, "none")); err != nil {
		t.Errorf("a directory that is not there: %v", err)
	}
}
