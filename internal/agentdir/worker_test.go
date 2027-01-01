// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/proctree"
)

// Only TestBundleEnds is about the time that a worker may take.
func TestMain(m *testing.M) {
	workerTime = time.Minute
	os.Exit(m.Run())
}

func TestBundleSurvivesHostileSource(t *testing.T) {
	const n = 100_000
	for name, code := range map[string]string{
		"brackets":  strings.Repeat("[", n) + strings.Repeat("]", n),
		"operators": strings.Repeat("!", n) + "1",
		"arrows":    strings.Repeat("()=>", n) + "1",
		"members":   "a" + strings.Repeat(".a", n),
	} {
		_, problems, err := Bundle(functions("inbox/a.ts", "export default "+code), "inbox/a.ts")
		want := "inbox/a.ts cannot be bundled: it or a file it imports is nested too deeply, or needs too much memory. Make it simpler."
		if err != nil || len(problems) != 1 || problems[0] != want {
			t.Errorf("%s: %v %.200v", name, err, problems)
		}
	}
}

func TestBundleEnds(t *testing.T) {
	defer func(d time.Duration) { workerTime = d }(workerTime)
	workerTime = time.Second
	tree := observed{functions("inbox/a.ts", "export default 1;\n"), func() { time.Sleep(workerTime) }}
	_, problems, err := Bundle(tree, "inbox/a.ts")
	want := "inbox/a.ts takes more than 1s to bundle. Make it and what it imports simpler."
	if err != nil || len(problems) != 1 || problems[0] != want {
		t.Errorf("%v %v", err, problems)
	}
}

type unreadable struct {
	fake
	path string
	err  error
}

func (u unreadable) Read(p string) ([]byte, error) {
	if p == u.path {
		return nil, u.err
	}
	return u.fake.Read(p)
}

func TestBundleSaysWhenATreeCannotBeRead(t *testing.T) {
	gone := errors.New("the database is gone")
	tree := unreadable{functions("inbox/a.ts", "import '../lib/b';\nexport default 1;\n", "lib/b.ts", ""), "lib/b.ts", gone}
	if m, problems, err := Bundle(tree, "inbox/a.ts"); m != nil || problems != nil || !errors.Is(err, gone) {
		t.Errorf("%v %v %v", m, problems, err)
	}
}

type observed struct {
	fake
	reading func()
}

func (o observed) Read(p string) ([]byte, error) {
	o.reading()
	return o.fake.Read(p)
}

// Whoever stops the caller signals its process group. A worker in that group would end first, and the caller would
// report the file it bundles as wrong.
func TestBundleRunsOutsideTheGroupOfItsCaller(t *testing.T) {
	var groups []int
	tree := observed{functions("inbox/a.ts", "export default 1;\n"), func() {
		for _, p := range proctree.Snapshot() {
			if group, err := syscall.Getpgid(p.PID); err == nil && p.PPID == os.Getpid() {
				groups = append(groups, group)
			}
		}
	}}
	if _, problems, err := Bundle(tree, "inbox/a.ts"); err != nil || len(problems) > 0 {
		t.Fatal(err, problems)
	}
	if len(groups) != 1 || groups[0] == syscall.Getpgrp() {
		t.Errorf("while a file is read the children are in the groups %v, and this process is in %d", groups, syscall.Getpgrp())
	}
}

func TestBundleSideBySide(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 3 * maxWorkers {
		wg.Go(func() {
			m, problems, err := Bundle(functions("inbox/a.ts", fmt.Sprintf("export default %d;\n", i)), "inbox/a.ts")
			if err != nil || len(problems) > 0 || !strings.Contains(string(m.Code), fmt.Sprintf("default = %d;", i)) {
				t.Errorf("%d: %v %v", i, err, problems)
			}
		})
	}
	wg.Wait()
}
