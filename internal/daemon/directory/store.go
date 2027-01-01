// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	maxPacks     = 50
	storeTimeout = 10 * time.Minute
)

// repository has the files a repository needs besides packs. git init syncs none and leaves a damaged one as it is.
var repository = map[string]string{
	"HEAD":   "ref: " + mainRef + "\n",
	"config": "[core]\n\tbare = true\n\tsharedRepository = 0644\n",
	// The directory's .gitattributes have no say in what git archive writes.
	"info/attributes": "* !text !eol !crlf !ident !filter !working-tree-encoding !export-ignore !export-subst\n",
}

// store has the objects of every version, as the gateway sent them. It has no refs. Beside them is what paddockd keeps
// for this agent, so that none of it counts when the disk is a copy of another agent's.
type store struct {
	dir string
	git git
	gw  linkv1.DaemonGatewayClient
	log *slog.Logger

	receiving chan struct{}
	packing   sync.Mutex
}

func newStore(dir string, gw linkv1.DaemonGatewayClient, log *slog.Logger) *store {
	return &store{dir: dir, gw: gw, log: log, receiving: make(chan struct{}, 1),
		git: git{dir: filepath.Dir(dir), args: []string{"--git-dir=" + dir}, timeout: storeTimeout}}
}

func (s *store) path(name string) string { return filepath.Join(s.dir, name) }

// open makes the store. What a kill cut goes first, and so does what paddockd kept here for another agent.
func (s *store) open() (err error) {
	parent, own := filepath.Split(s.dir)
	for _, pattern := range []string{"*.git", "incoming-*", "live", own + "/*.lock", own + "/objects/pack/*tmp*"} {
		left, _ := filepath.Glob(parent + pattern)
		for _, name := range left {
			if name != s.dir {
				err = errors.Join(err, removeAll(name))
			}
		}
	}
	for _, dir := range []string{"", "live", own, own + "/info", own + "/objects", own + "/refs"} {
		err = errors.Join(err, os.MkdirAll(parent+dir, 0o755), os.Chmod(parent+dir, 0o755))
	}
	for name, content := range repository {
		err = errors.Join(err, putFile(s.path(name), content, 0o644))
	}
	return err
}

// last is the number of the latest pack that came. One that comes twice does no harm.
func (s *store) last() (last int64) {
	b, _ := os.ReadFile(s.path("last"))
	last, _ = strconv.ParseInt(string(b), 10, 64)
	return last
}

// whole has git look for all that these versions need and the one in use does not. git says no when it cannot read it.
func (s *store) whole(ctx context.Context, al, inUse *linkv1.AgentLive) error {
	live := al.GetLive().GetCommit()
	named := append(slices.Collect(maps.Values(al.GetTemplate().GetCommits())), live,
		cmp.Or(al.GetLastGood().GetCommit(), live), "^"+cmp.Or(inUse.GetLive().GetCommit(), emptyTree))
	in := strings.NewReader(strings.Join(named, "\n") + "\n")
	_, err := s.git.input(ctx, in, "rev-list", "--objects", "--quiet", "--stdin")
	return err
}

// fetch has the gateway send what the store lacks. When git still cannot read it all, every pack comes anew.
func (s *store) fetch(ctx context.Context, al, inUse *linkv1.AgentLive) error {
	for _, anew := range []bool{false, true} {
		err := s.whole(ctx, al, inUse)
		if !saidNo(err) {
			return err
		}
		if anew {
			s.log.Warn("directory: every pack comes anew", "err", err)
		}
		if err = s.receive(ctx, anew); err != nil && (anew || !saidNo(err)) {
			return err
		}
	}
	return s.whole(ctx, al, inUse)
}

// receive gets the packs that came after the last one, or every pack in place of those that are here.
func (s *store) receive(ctx context.Context, anew bool) error {
	select {
	case s.receiving <- struct{}{}:
		defer func() { <-s.receiving }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if anew {
		s.packing.Lock() // a repack removes packs by name, and the same names come again
		defer s.packing.Unlock()
		if err := errors.Join(os.RemoveAll(s.path("last")), os.RemoveAll(s.path("objects/pack"))); err != nil {
			return err
		}
	}
	last := s.last()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := s.gw.GetPacks(ctx, &linkv1.GetPacksRequest{After: last})
	if err != nil {
		return err
	}
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		pack, number := &packReader{stream: stream, part: part}, part.GetNumber()
		if _, err := s.git.input(ctx, pack, "index-pack", "--stdin", "--strict"); err != nil {
			return fmt.Errorf("pack %d: %w", number, cmp.Or(pack.err, err))
		}
		last = max(last, number)
		if err := os.WriteFile(s.path("last"), strconv.AppendInt(nil, last, 10), 0o644); err != nil {
			return err
		}
	}
}

// packReader is one pack of the stream, which comes in parts.
type packReader struct {
	stream grpc.ServerStreamingClient[linkv1.PackPart]
	part   *linkv1.PackPart
	err    error
}

func (p *packReader) Read(b []byte) (int, error) {
	for len(p.part.GetData()) == 0 {
		if p.part.GetLast() {
			return 0, io.EOF
		}
		if p.part, p.err = p.stream.Recv(); p.err != nil {
			return 0, p.err
		}
	}
	n := copy(b, p.part.Data)
	p.part.Data = p.part.Data[n:]
	return n, nil
}

// with adds a pack for as long as use runs. The store itself gets nothing.
func (s *store) with(ctx context.Context, pack []byte, use func(git)) error {
	dir, err := os.MkdirTemp(filepath.Dir(s.dir), "incoming-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	g := s.git.with("GIT_OBJECT_DIRECTORY="+dir, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+s.path("objects"))
	g.args = append(slices.Clone(g.args), "-c", "core.fsync=none")
	if _, err := g.input(ctx, bytes.NewReader(pack), "index-pack", "--stdin", "--strict"); err != nil {
		return err
	}
	use(g)
	return nil
}

// repack makes one pack of many, and nothing waits for it.
func (s *store) repack(ctx context.Context) {
	packs, _ := filepath.Glob(s.path("objects/pack/*.pack"))
	if len(packs) <= maxPacks || !s.packing.TryLock() {
		return
	}
	go func() {
		defer s.packing.Unlock()
		if _, err := s.git.run(ctx, "repack", "-a", "-d", "-k", "--quiet"); err != nil && ctx.Err() == nil {
			s.log.Warn("directory: making one pack of many", "err", err)
		}
	}()
}
