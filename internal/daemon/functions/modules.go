// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/atomicfile"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	loadLimit = 10 * time.Second
	atOnce    = 4
)

// module is the code of an entry, as it was put in place for node.
type module struct {
	name        string
	File        string   `json:"file"`
	Digest      string   `json:"digest"`
	Inputs      []string `json:"inputs"`
	Path        string   `json:"path"`
	PackagesDir string   `json:"packagesDir,omitempty"`
	err         string
}

func each[T any](width int, items []T, f func(i int, item T)) {
	var g errgroup.Group
	g.SetLimit(width)
	for i, item := range items {
		g.Go(func() error {
			f(i, item)
			return nil
		})
	}
	g.Wait()
}

func (h *Host) Load(ctx context.Context, tree agentdir.Tree, def *linkv1.Definition) *linkv1.LoadedEntries {
	env, names := h.environ(def), slices.Sorted(maps.Keys(def.Inbox))
	out := &linkv1.LoadedEntries{Entries: make([]*linkv1.LoadedEntry, len(names))}
	each(len(names), names, func(i int, name string) {
		m := &module{name: name, File: def.Inbox[name]}
		h.build(ctx, tree, m, env)
		out.Entries[i] = h.load(ctx, m, env)
	})
	return out
}

func (h *Host) build(ctx context.Context, tree agentdir.Tree, m *module, env []string) {
	b, problems, err := agentdir.Bundle(tree, m.File)
	if err != nil {
		m.err = err.Error()
		return
	}
	if len(problems) > 0 {
		m.err = strings.Join(problems, "\n")
		return
	}
	m.Digest, m.Inputs = b.Digest, b.Inputs
	dir := filepath.Join(h.o.Dir, "code")
	if len(b.Packages) > 0 {
		if err := h.packages(ctx, tree, m, env); err != nil {
			m.err = err.Error()
			return
		}
		dir = m.PackagesDir
	}
	sum := sha256.Sum256(b.Code)
	m.Path = filepath.Join(dir, hex.EncodeToString(sum[:16])+".mjs")
	if h.touch(m.Path) {
		return
	}
	if err := atomicfile.Write(m.Path, bytes.NewReader(b.Code), 0o644); err != nil {
		m.err = fmt.Sprintf("%s cannot be put in place: %v", m.File, err)
	}
}

func (h *Host) load(ctx context.Context, m *module, env []string) *linkv1.LoadedEntry {
	entry := &linkv1.LoadedEntry{Name: m.name, File: m.File, Digest: m.Digest, Inputs: m.Inputs, Error: m.err}
	if m.err != "" {
		return entry
	}
	h.mu.Lock()
	found := h.loaded[m.Digest]
	h.mu.Unlock()
	if found == nil {
		h.slots <- struct{}{}
		o, err := h.execute(ctx, env, &task{Op: "load", Name: m.name, Code: m.Path}, loadLimit)
		<-h.slots
		if err != nil {
			entry.Error = err.Error()
			return entry
		}
		if f := m.failure("load", o, loadLimit); f != nil {
			entry.Error = h.mask(f.line())
			return entry
		}
		found = o.result
		h.mu.Lock()
		h.loaded[m.Digest] = found
		h.mu.Unlock()
	}
	entry.Connects, entry.Schedule = found.Connects, found.Schedule
	return entry
}

// touch says whether path is there, and that it is in use now.
func (h *Host) touch(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	return os.Chtimes(path, now, now) == nil
}
