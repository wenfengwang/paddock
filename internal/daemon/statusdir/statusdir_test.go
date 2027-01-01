// SPDX-License-Identifier: AGPL-3.0-only

package statusdir

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/daemon/account"
)

type env struct {
	t      *testing.T
	home   string
	status string
	files  *Files
}

func start(t *testing.T) *env {
	t.Helper()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".paddock"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, home: home, status: filepath.Join(home, ".paddock", "status"), files: NewFiles(home, account.Current())}
}

func (e *env) write(agent any, sessions map[string]any) {
	e.t.Helper()
	if err := e.files.Write(agent, sessions); err != nil {
		e.t.Fatal(err)
	}
}

// put writes a file of an earlier daemon's.
func (e *env) put(name string) {
	e.t.Helper()
	file := filepath.Join(e.status, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("old"), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// want compares the whole directory: each file's name and text, in order.
func (e *env) want(files ...string) {
	e.t.Helper()
	var got []string
	err := filepath.WalkDir(e.status, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		got = append(got, strings.TrimPrefix(p, e.status+"/")+" "+strings.TrimSpace(string(b)))
		return err
	})
	if err != nil || !slices.Equal(got, files) {
		e.t.Fatalf("status/ holds %q, %v; want %q", got, err, files)
	}
}

func (e *env) stat(name string) fs.FileInfo {
	e.t.Helper()
	fi, err := os.Stat(filepath.Join(e.status, name))
	if err != nil {
		e.t.Fatal(err)
	}
	return fi
}

func TestTheFilesAreWhatWasSaidLast(t *testing.T) {
	e := start(t)
	e.write("a", map[string]any{"ses_1": "one", "ses_2": "two"})
	e.want(`agent.json "a"`, `sessions/ses_1.json "one"`, `sessions/ses_2.json "two"`)
	agent, first := e.stat("agent.json"), e.stat("sessions/ses_1.json")
	if first.Mode().Perm() != 0o444 || e.stat("sessions").Mode().Perm() != 0o755 {
		t.Errorf("modes %v and %v", first.Mode(), e.stat("sessions").Mode())
	}

	e.write("b", map[string]any{"ses_1": "one", "ses_3": "three"})
	e.want(`agent.json "b"`, `sessions/ses_1.json "one"`, `sessions/ses_3.json "three"`)
	if !os.SameFile(first, e.stat("sessions/ses_1.json")) || os.SameFile(agent, e.stat("agent.json")) {
		t.Error("only a file that changed is written")
	}

	if err := os.RemoveAll(e.status); err != nil {
		t.Fatal(err)
	}
	e.write("b", map[string]any{"ses_1": "one"})
	e.want(`agent.json "b"`, `sessions/ses_1.json "one"`)
}

func TestWhatAnEarlierDaemonLeftIsReplaced(t *testing.T) {
	e := start(t)
	for _, name := range []string{"agent.json", "sessions/ses_1.json", "sessions/ses_gone.json", "sessions/.ses_1.json", "sessions/a/b", "inbox/github.json"} {
		e.put(name)
	}
	e.write("a", map[string]any{"ses_1": "one"})
	e.want(`agent.json "a"`, `inbox/github.json old`, `sessions/ses_1.json "one"`)
}

func TestWhatIsNotPaddocksGivesWay(t *testing.T) {
	for name, put := range map[string]func(e *env, elsewhere string) error{
		"a file": func(e *env, _ string) error { return os.WriteFile(e.status, nil, 0o644) },
		"a link": func(e *env, elsewhere string) error { return os.Symlink(elsewhere, e.status) },
		"a link for the sessions": func(e *env, elsewhere string) error {
			return errors.Join(os.Mkdir(e.status, 0o755), os.Symlink(elsewhere, filepath.Join(e.status, "sessions")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, elsewhere := start(t), t.TempDir()
			if err := errors.Join(put(e, elsewhere), os.WriteFile(filepath.Join(elsewhere, "mine"), nil, 0o644)); err != nil {
				t.Fatal(err)
			}
			e.write("a", map[string]any{"ses_1": "one"})
			e.want(`agent.json "a"`, `sessions/ses_1.json "one"`)
			if left, err := os.ReadDir(elsewhere); err != nil || len(left) != 1 || left[0].Name() != "mine" {
				t.Errorf("elsewhere there are %v, %v", left, err)
			}
		})
	}
}

func TestNobodyReadsHalfAFile(t *testing.T) {
	e := start(t)
	e.write("", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 300 {
			if err := e.files.Write(strings.Repeat("x", i%2*20000), nil); err != nil {
				t.Error(err)
			}
		}
	}()
	for {
		b, err := os.ReadFile(filepath.Join(e.status, "agent.json"))
		if err != nil || !json.Valid(b) {
			t.Fatalf("read %d bytes, %v", len(b), err)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}
