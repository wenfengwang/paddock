// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type fakeFunctions struct {
	mu       sync.Mutex
	calls    []string
	dirs     []string
	loading  func(ctx context.Context)
	settling func(ctx context.Context, commit string)
}

func (f *fakeFunctions) record(dir, format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	if dir != "" {
		f.dirs = append(f.dirs, dir)
	}
}

func (f *fakeFunctions) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func (f *fakeFunctions) used(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dirs[n]
}

func (f *fakeFunctions) Load(ctx context.Context, tree agentdir.Tree, def *linkv1.Definition) *linkv1.LoadedEntries {
	if f.loading != nil {
		f.loading(ctx)
	}
	out := &linkv1.LoadedEntries{}
	for name, file := range def.GetInbox() {
		code, err := tree.Read(file)
		f.record("", "load %s: %s", name, strings.TrimSpace(string(code)))
		if err != nil || strings.Contains(string(code), "oops") {
			out.Error = file + `:1:1 Expected ")" but found "{"`
			continue
		}
		out.Entries = append(out.Entries, &linkv1.LoadedEntry{Name: name, File: file, Digest: fmt.Sprintf("%x", code)})
	}
	return out
}

func (f *fakeFunctions) Use(v *linkv1.Version, dir string, _ func(context.Context, string) bool) {
	var names []string
	for _, e := range v.GetInbox() {
		names = append(names, e.GetName())
	}
	f.record(dir, "use %s %v", v.GetCommit()[:7], names)
}

func (f *fakeFunctions) Settle(ctx context.Context, commit string, _ []*linkv1.InboxRunRef) []string {
	if f.settling != nil {
		f.settling(ctx, commit)
	}
	f.record("", "settle %s", commit[:7])
	return []string{"github: event 41, which had failed, ran again and is done"}
}

func TestACommitLoadsItsFunctionsAndUsesThem(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fns := &fakeFunctions{}
	e.fns = fns
	e.gw.SetDirectory(firstFiles)
	e.gw.Judge(func(p *linkv1.PushCommit, _ map[string]string) ([]string, []string) {
		var loaded []string
		for _, l := range p.GetLoaded().GetEntries() {
			loaded = append(loaded, l.GetName()+" "+l.GetFile())
		}
		fns.record("", "push %s %v", p.GetCommit()[:7], loaded)
		return []string{"github: https://paddock.test/v1/inbox/github"}, nil
	})
	e.boot()
	e.created()
	first := e.id("HEAD")
	if got, want := fns.take(), []string{"use " + first[:7] + " []"}; !slices.Equal(got, want) {
		t.Fatalf("at the start: %q, want %q", got, want)
	}

	e.write("paddock.yaml", "instructions: AGENTS.md\ninbox:\n  github: inbox/github.ts\n")
	e.write("inbox/github.ts", "export default () => {}\n")
	got := e.commit("take GitHub's events")
	id := e.id("HEAD")
	if want := []string{"Live: " + id[:7], "  github: https://paddock.test/v1/inbox/github", "  github: event 41, which had failed, ran again and is done"}; !slices.Equal(got, want) {
		t.Errorf("git commit printed %q, want %q", got, want)
	}
	if got, want := fns.take(), []string{"load github: export default () => {}", "push " + id[:7] + " [github inbox/github.ts]", "use " + id[:7] + " [github]", "settle " + id[:7]}; !slices.Equal(got, want) {
		t.Errorf("the functions saw %q, want %q", got, want)
	}

	e.write("inbox/github.ts", "oops\n")
	if got, want := e.commit("a mistake"), []string{`Rejected: inbox/github.ts:1:1 Expected ")" but found "{"`, nothingChanged}; !slices.Equal(got, want) {
		t.Errorf("git commit printed %q, want %q", got, want)
	}
	if got, want := fns.take(), []string{"load github: oops"}; !slices.Equal(got, want) {
		t.Errorf("a refused commit: the functions saw %q, want %q", got, want)
	}

	e.gw.Commit("by the developer", map[string]string{"skills/a/x.md": "x2\n"})
	e.eventually("the developer's version is used", func() bool { return e.dir.live.Load().GetLive().GetCommit() == e.gw.LiveCommit() })
	if got, want := fns.take(), []string{"use " + e.gw.LiveCommit()[:7] + " [github]"}; !slices.Equal(got, want) {
		t.Errorf("the developer's commit: the functions saw %q, want %q", got, want)
	}
	for n, kept := range []bool{false, true, true} {
		e.eventually(fmt.Sprintf("the directory of use %d is there: %v", n, kept), func() bool {
			_, err := os.Stat(fns.used(n))
			return (err == nil) == kept
		})
	}
}
