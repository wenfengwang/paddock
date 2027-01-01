// SPDX-License-Identifier: AGPL-3.0-only

// Package statusdir writes ~/.paddock/status, which the agent reads and nobody else.
package statusdir

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/wenfengwang/paddock/internal/daemon/account"
)

const Dir = ".paddock/status"

type Files struct {
	dir  string
	user *account.User
}

func NewFiles(home string, user *account.User) *Files {
	return &Files{dir: filepath.Join(home, Dir), user: user}
}

// Write brings agent.json and the files of the sessions up to date, and removes those of other sessions.
func (f *Files) Write(agent any, sessions map[string]any) error {
	dir := filepath.Join(f.dir, "sessions")
	want := map[string][]byte{filepath.Join(f.dir, "agent.json"): Encode(agent)}
	for id, v := range sessions {
		want[filepath.Join(dir, id+".json")] = Encode(v)
	}
	return f.user.Do(func() error {
		err := errors.Join(MakeDir(f.dir), MakeDir(dir))
		there, _ := os.ReadDir(dir)
		for _, e := range there {
			if file := filepath.Join(dir, e.Name()); want[file] == nil {
				err = errors.Join(err, os.RemoveAll(file))
			}
		}
		for file, b := range want {
			if have, rerr := os.ReadFile(file); rerr != nil || !bytes.Equal(have, b) {
				err = errors.Join(err, Replace(file, b))
			}
		}
		return err
	})
}

// MakeDir makes a directory of status/. What the agent has put in its place goes, so that a link leads to no other file.
func MakeDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		os.Remove(dir)
	}
	return os.MkdirAll(dir, 0o755)
}

// Replace writes a file for the agent in one step, so that nobody reads half of it.
func Replace(file string, b []byte) error {
	tmp := filepath.Join(filepath.Dir(file), "."+filepath.Base(file))
	os.Remove(tmp) // a killed write left it
	err := errors.Join(MakeDir(filepath.Dir(file)), os.WriteFile(tmp, b, 0o444))
	if err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func Encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		return nil
	}
	return b.Bytes()
}
