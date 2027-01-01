// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	cacheLimit    = 1 << 30
	cacheOverhead = 64 << 10
)

type Options struct {
	Pool *pgxpool.Pool
	Dir  string
}

type Cache struct {
	pool  *pgxpool.Pool
	git   *git
	dir   string
	root  string
	limit int64

	mu     sync.Mutex
	closed bool
	repos  map[string]*cachedRepo
	size   int64
	uses   int64
}

type cachedRepo struct {
	lock  chan struct{}
	dir   string
	size  int64
	users int
	used  int64
}

func New(ctx context.Context, o Options) (*Cache, error) {
	bin, err := findGit(ctx)
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(o.Dir, "paddock-directory-")
	if err != nil {
		return nil, fmt.Errorf("directory: make a place for the agents' repositories: %w", err)
	}
	return &Cache{pool: o.Pool, git: newGit(bin), dir: o.Dir, root: root, limit: cacheLimit, repos: map[string]*cachedRepo{}}, nil
}

func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return os.RemoveAll(c.root)
}

// Do runs fn on a copy of the agent's repository. When git fails on one that was there before, files of it may be gone, as a
// cleaner of temporary files takes them: then fn runs once more, on a new copy.
func (c *Cache) Do(ctx context.Context, agentID string, fn func(*Repo) error) error {
	r := &Repo{c: c}
	err := c.do(ctx, agentID, r, fn)
	var failed *gitError
	if errors.As(err, &failed) && !r.fresh {
		return c.do(ctx, agentID, &Repo{c: c, lost: r.dir}, fn)
	}
	return err
}

func (c *Cache) do(ctx context.Context, agentID string, r *Repo, fn func(*Repo) error) (err error) {
	if r.work, err = c.tempDir("work-"); err != nil {
		return err
	}
	defer os.RemoveAll(r.work)
	for _, dir := range []string{"home", "files", "objects/pack"} {
		if err := os.MkdirAll(filepath.Join(r.work, dir), 0o700); err != nil {
			return fmt.Errorf("directory: make a place for new objects: %w", err)
		}
	}
	cached := c.acquire(agentID)
	defer c.release(cached)
	if err := c.restore(ctx, agentID, cached, r); err != nil {
		return err
	}
	return fn(r)
}

func (c *Cache) tempDir(name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dir, err := os.MkdirTemp(c.root, name)
	if errors.Is(err, fs.ErrNotExist) && !c.closed {
		if err = os.MkdirAll(c.root, 0o700); err == nil {
			dir, err = os.MkdirTemp(c.root, name)
		}
	}
	if err != nil {
		return "", fmt.Errorf("directory: make a place for new objects: %w", err)
	}
	return dir, nil
}

// tempFile makes a file without a name, which is gone when it is closed.
func (c *Cache) tempFile() (*os.File, error) {
	f, err := os.CreateTemp(c.dir, "paddock-pack-")
	if err == nil {
		err = os.Remove(f.Name())
	}
	if err != nil {
		return nil, fmt.Errorf("directory: make a file: %w", err)
	}
	return f, nil
}

func (c *Cache) acquire(agentID string) *cachedRepo {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached := c.repos[agentID]
	if cached == nil {
		cached = &cachedRepo{lock: make(chan struct{}, 1)}
		c.repos[agentID] = cached
	}
	c.uses++
	cached.users++
	cached.used = c.uses
	return cached
}

func (c *Cache) resize(cached *cachedRepo, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size += size - cached.size
	cached.size = size
}

func (c *Cache) release(cached *cachedRepo) {
	c.mu.Lock()
	cached.users--
	var dropped []string
	for c.size > c.limit {
		oldest := ""
		for id, l := range c.repos {
			if l.users == 0 && (oldest == "" || l.used < c.repos[oldest].used) {
				oldest = id
			}
		}
		if oldest == "" {
			break
		}
		c.size -= c.repos[oldest].size
		dropped = append(dropped, c.repos[oldest].dir)
		delete(c.repos, oldest)
	}
	c.mu.Unlock()
	for _, dir := range dropped {
		os.RemoveAll(dir)
	}
}

func (c *Cache) restore(ctx context.Context, agentID string, cached *cachedRepo, r *Repo) error {
	select {
	case cached.lock <- struct{}{}:
		defer func() { <-cached.lock }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if r.fresh = cached.dir == "" || cached.dir == r.lost; r.fresh {
		os.RemoveAll(cached.dir)
		dir, err := c.tempDir("agent-")
		if err == nil {
			_, err = c.git.run(ctx, command{home: r.home(), args: []string{"init", "--quiet", "--bare", "--template=", "--object-format=sha1", "--initial-branch=main", dir}, limit: 1 << 10})
		}
		if err != nil {
			os.RemoveAll(dir)
			return fmt.Errorf("directory: make a repository: %w", err)
		}
		cached.dir = dir
	}
	r.dir = cached.dir
	err := errPackGone
	for errors.Is(err, errPackGone) {
		if r.State, err = ReadState(ctx, c.pool, agentID); err != nil {
			return err
		}
		for _, p := range r.State.packs {
			if err = c.fetch(ctx, r, p); err != nil {
				break
			}
		}
	}
	if err != nil {
		return err
	}
	size, err := prune(cached.dir, r.State.packs)
	c.resize(cached, size+cacheOverhead)
	return err
}

func (c *Cache) fetch(ctx context.Context, r *Repo, p *storedPack) error {
	if _, err := os.Stat(filepath.Join(r.dir, "objects/pack", p.name()+".idx")); err == nil {
		return nil
	}
	file, err := c.tempFile()
	if err != nil {
		return err
	}
	defer file.Close()
	err = p.read(ctx, c.pool, func(part []byte, _ bool) error {
		_, err := file.Write(part)
		return err
	})
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		return err
	}
	out, err := c.git.run(ctx, command{home: r.home(), env: []string{"GIT_DIR=" + r.dir}, args: []string{"index-pack", "--stdin"}, in: file, limit: 1 << 10})
	if err != nil {
		return fmt.Errorf("directory: restore pack %d of %s: %w", p.Number, p.AgentID, err)
	}
	if got := string(bytes.TrimPrefix(bytes.TrimSpace(out), []byte("pack\t"))); got != p.Checksum {
		return fmt.Errorf("directory: pack %d of %s is %s and not %s", p.Number, p.AgentID, got, p.Checksum)
	}
	return nil
}

func prune(dir string, packs []*storedPack) (int64, error) {
	files, err := os.ReadDir(filepath.Join(dir, "objects/pack"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("directory: list the packs: %w", err)
	}
	keep := map[string]bool{}
	for _, p := range packs {
		keep[p.name()] = true
	}
	var size int64
	var indexes, others []string
	for _, f := range files {
		base, ext, _ := strings.Cut(f.Name(), ".")
		switch {
		case keep[base]:
			if info, err := f.Info(); err == nil {
				size += info.Size()
			}
		case ext == "idx":
			indexes = append(indexes, f.Name())
		default:
			others = append(others, f.Name())
		}
	}
	for _, name := range append(indexes, others...) {
		if err := os.Remove(filepath.Join(dir, "objects/pack", name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, fmt.Errorf("directory: drop a pack that was merged: %w", err)
		}
	}
	return size, nil
}
