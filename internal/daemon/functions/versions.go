// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	firstReload = time.Minute
	lastReload  = time.Hour
	keepUnused  = time.Hour
)

type version struct {
	commit      string
	has         func(ctx context.Context, commit string) bool
	def         *linkv1.Definition
	tree        func() (agentdir.Tree, error)
	entries     map[string]*entry
	connections map[string]*linkv1.EntryConnection // nil for one that is not over yet
	settled     chan struct{}
}

type entry struct {
	*linkv1.VersionEntry
	building sync.Mutex
	module   *module
	reported *linkv1.LoadedEntry
}

// source is a module that was opened, and is closed by the same code.
type source struct {
	module
	State  json.RawMessage `json:"state,omitempty"`
	Closed bool            `json:"closed,omitempty"`
}

func (h *Host) Use(v *linkv1.Version, dir string, has func(ctx context.Context, commit string) bool) {
	next := &version{commit: v.GetCommit(), has: has, def: v.GetDefinition(), entries: map[string]*entry{},
		tree:        sync.OnceValues(func() (agentdir.Tree, error) { return agentdir.Dir(dir) }),
		connections: map[string]*linkv1.EntryConnection{}, settled: make(chan struct{})}
	for _, e := range v.GetInbox() {
		next.entries[e.GetName()] = &entry{VersionEntry: e}
	}
	h.mu.Lock()
	live := h.live
	same := live != nil && live.commit == next.commit
	if !same {
		h.live = next
		close(h.changed)
		h.changed = make(chan struct{})
	}
	h.mu.Unlock()
	if same {
		h.spawn(func() { h.reportAgain(live, v) })
		return
	}
	h.State(nil)
	h.spawn(func() { h.prepare(next) })
}

func (v *version) names() map[string]bool {
	names := map[string]bool{}
	if v != nil {
		for name := range v.entries {
			names[name] = true
		}
	}
	return names
}

// since answers the live version once commit is in its history. The commit itself may never be used here, because the
// next one can replace it before. When ctx ends first, since answers whatever is live.
func (h *Host) since(ctx context.Context, commit string) *version {
	for {
		h.mu.Lock()
		live, changed := h.live, h.changed
		h.mu.Unlock()
		if live != nil && live.has(ctx, commit) {
			return live
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return live
		}
	}
}

func (h *Host) current(v *version) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live == v
}

func (h *Host) prepare(v *version) {
	h.ahead(h.environ(v.def))
	failed := h.ready(v, slices.SortedFunc(maps.Values(v.entries), func(a, b *entry) int { return strings.Compare(a.GetName(), b.GetName()) }))
	close(v.settled)
	h.removeUnused()
	for wait := firstReload; len(failed) > 0 && clock.Sleep(h.ctx, h.o.Clock, wait) && h.current(v); wait = min(2*wait, lastReload) {
		failed = h.ready(v, failed)
	}
}

// ready loads entries, reports what the gateway does not know of them, and connects them. It answers those that do not load.
func (h *Host) ready(v *version, entries []*entry) (failed []*entry) {
	env := h.environ(v.def)
	modules, loaded := make([]*module, len(entries)), make([]*linkv1.LoadedEntry, len(entries))
	each(len(entries), entries, func(i int, e *entry) {
		modules[i] = h.built(v, e)
		if e.GetDigest() == "" {
			loaded[i] = h.load(h.ctx, modules[i], env)
		}
	})
	var news []*linkv1.LoadedEntry
	h.mu.Lock()
	for i, e := range entries {
		if modules[i].err != "" || loaded[i].GetError() != "" {
			failed = append(failed, e)
		}
		if loaded[i] != nil && !proto.Equal(loaded[i], e.reported) {
			news, e.reported = append(news, loaded[i]), loaded[i]
		}
	}
	h.mu.Unlock()
	h.report(v, news, nil)
	connections := h.connect(v, env, entries, modules)
	h.spawn(func() { h.report(v, nil, connections) })
	return failed
}

func (h *Host) built(v *version, e *entry) *module {
	e.building.Lock()
	defer e.building.Unlock()
	if m := e.module; m != nil && m.err == "" {
		h.touch(m.Path)
		h.touch(m.PackagesDir)
		return m
	}
	m := &module{name: e.GetName(), File: v.def.GetInbox()[e.GetName()]}
	if tree, err := v.tree(); err != nil {
		m.err = err.Error()
	} else {
		h.build(h.ctx, tree, m, h.environ(v.def))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e.module = m
	return m
}

// reportAgain is for a gateway that asks for what it was told before.
func (h *Host) reportAgain(v *version, asked *linkv1.Version) {
	select {
	case <-v.settled:
	default:
		return
	}
	var loaded []*linkv1.LoadedEntry
	var connections []*linkv1.EntryConnection
	h.mu.Lock()
	for _, e := range asked.GetInbox() {
		if known := v.entries[e.GetName()]; e.GetDigest() == "" && known != nil && known.reported != nil {
			loaded = append(loaded, known.reported)
		}
	}
	for _, c := range v.connections {
		if c != nil && len(loaded) > 0 {
			connections = append(connections, c)
		}
	}
	h.mu.Unlock()
	h.report(v, loaded, connections)
}

func (h *Host) report(v *version, loaded []*linkv1.LoadedEntry, connections []*linkv1.EntryConnection) {
	if len(loaded)+len(connections) == 0 {
		return
	}
	in := &linkv1.ReportInboxEntriesRequest{Commit: v.commit, Loaded: &linkv1.LoadedEntries{Entries: loaded}, Connections: connections}
	err := link.Call(h.ctx, h.o.Clock, func(ctx context.Context) error {
		_, err := h.o.Gateway.ReportInboxEntries(ctx, in)
		return err
	})
	if err != nil {
		h.log.Warn("inbox: the entries were not reported", "commit", v.commit, "err", err)
	}
}

func (h *Host) connect(v *version, env []string, entries []*entry, modules []*module) (out []*linkv1.EntryConnection) {
	h.connecting.Lock()
	defer h.connecting.Unlock()
	if !h.current(v) {
		return nil
	}
	sources := h.sources()
	jobs := map[string]func() *linkv1.EntryConnection{}
	for i, e := range entries {
		m, s := modules[i], sources[e.GetName()]
		switch {
		case e.GetClosed() || m.err != "":
		case s != nil && !s.Closed && s.Digest == m.Digest:
			if !e.GetConnected() {
				jobs[m.name] = func() *linkv1.EntryConnection { return &linkv1.EntryConnection{Name: m.name} }
			}
		case e.reported.GetConnects(), e.GetDigest() != "" && !e.GetConnected():
			jobs[m.name] = func() *linkv1.EntryConnection { return h.open(m, e.GetUrl(), env, s) }
		}
	}
	for name, s := range sources {
		if v.entries[name] == nil && !s.Closed {
			jobs[name] = func() *linkv1.EntryConnection { return h.close(s, env) }
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	defer h.begin()()
	names := slices.Sorted(maps.Keys(jobs))
	h.mu.Lock()
	for _, name := range names {
		v.connections[name] = nil
	}
	h.mu.Unlock()
	each(atOnce, names, func(_ int, name string) {
		c := jobs[name]()
		h.mu.Lock()
		defer h.mu.Unlock()
		if delete(v.connections, name); c != nil {
			v.connections[name], out = c, append(out, c)
		}
	})
	return out
}

func (h *Host) open(m *module, url string, env []string, old *source) *linkv1.EntryConnection {
	t := &task{Op: "open", Name: m.name, Code: m.Path, URL: url}
	if old != nil {
		t.State = old.State
	}
	o, why := h.call(m, t, env)
	if why == "" {
		if err := h.saveSource(&source{module: *m, State: o.State}); err != nil {
			why = fmt.Sprintf("%s was opened, but its state cannot be kept: %v", m.File, err)
		}
	}
	return &linkv1.EntryConnection{Name: m.name, Error: why}
}

func (h *Host) close(s *source, env []string) *linkv1.EntryConnection {
	o, why := h.call(&s.module, &task{Op: "close", Name: s.name, Code: s.Path, State: s.State}, env)
	if h.ctx.Err() != nil {
		return nil // the next paddockd closes it
	}
	if why != "" {
		s.Closed = true
		if err := h.saveSource(s); err != nil {
			h.log.Warn("inbox: a source's state was not written", "entry", s.name, "err", err)
		}
		return &linkv1.EntryConnection{Name: s.name, Close: true, Error: why}
	}
	if err := os.Remove(h.sourceFile(s.name)); err != nil {
		h.log.Warn("inbox: a source's state was not removed", "entry", s.name, "err", err)
	}
	if o.Absent {
		return nil
	}
	return &linkv1.EntryConnection{Name: s.name, Close: true}
}

func (h *Host) call(m *module, t *task, env []string) (*result, string) {
	limit := h.duration()
	o, err := h.execute(h.ctx, env, t, limit)
	if err != nil {
		return nil, err.Error()
	}
	if f := m.failure(t.Op, o, limit); f != nil {
		return nil, h.mask(f.line())
	}
	return o.result, ""
}

func (h *Host) duration() time.Duration {
	return time.Duration(h.limits().GetDurationMs()) * time.Millisecond
}

func (h *Host) sourceFile(name string) string { return filepath.Join(h.o.State, name+".json") }

func (h *Host) source(name string) *source {
	b, err := os.ReadFile(h.sourceFile(name))
	if err != nil {
		return nil
	}
	s := &source{module: module{name: name}}
	if err := json.Unmarshal(b, s); err != nil {
		h.log.Warn("inbox: a source's state cannot be read", "entry", name, "err", err)
		return nil
	}
	return s
}

func (h *Host) sources() map[string]*source {
	out := map[string]*source{}
	files, _ := os.ReadDir(h.o.State)
	for _, f := range files {
		if name, ok := strings.CutSuffix(f.Name(), ".json"); ok && !strings.HasPrefix(name, ".") {
			if s := h.source(name); s != nil {
				out[name] = s
			}
		}
	}
	return out
}

func (h *Host) saveSource(s *source) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.o.State, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(h.sourceFile(s.name), bytes.NewReader(b), 0o600)
}

// removeUnused removes the code and the packages that nothing has used for an hour, which is longer than a run. What the
// live version has and what a source needs for its close stays.
func (h *Host) removeUnused() {
	used := map[string]bool{}
	for _, s := range h.sources() {
		used[s.Path], used[s.PackagesDir] = true, true
	}
	var old []string
	h.mu.Lock()
	if h.live != nil {
		for _, e := range h.live.entries {
			if e.module != nil {
				used[e.module.Path], used[e.module.PackagesDir] = true, true
			}
		}
	}
	for _, pattern := range []string{"code/*", "packages/*", "packages/*/*.mjs*"} {
		found, _ := filepath.Glob(filepath.Join(h.o.Dir, pattern))
		for _, path := range found {
			info, err := os.Stat(path)
			if err == nil && !used[path] && time.Since(info.ModTime()) > keepUnused && os.Rename(path, path+".old") == nil {
				old = append(old, path+".old")
			}
		}
	}
	h.mu.Unlock()
	for _, path := range old {
		os.RemoveAll(path)
	}
}
