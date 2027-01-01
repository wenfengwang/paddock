// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/program"
)

const (
	installLimit = 5 * time.Minute
	installText  = 4 << 10
	installed    = ".ok"
)

func (h *Host) packages(ctx context.Context, tree agentdir.Tree, m *module, env []string) error {
	inputs, files, err := packageFiles(tree)
	if err != nil {
		return err
	}
	sum := sha256.New()
	for _, p := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(sum, "%s\x00%d\x00", p, len(files[p]))
		sum.Write(files[p])
	}
	id := hex.EncodeToString(sum.Sum(nil)[:16])
	dir := filepath.Join(h.o.Dir, "packages", id)
	m.Digest, m.Inputs, m.PackagesDir = m.Digest+"+"+id, append(m.Inputs, inputs...), dir
	done := make(chan error, 1)
	h.spawn(func() {
		_, err, _ := h.installs.Do(dir, func() (any, error) { return nil, h.install(dir, files, env) })
		done <- err
	})
	select {
	case err := <-done:
		return err
	case <-h.ctx.Done():
		return h.ctx.Err()
	case <-ctx.Done():
		return errors.New("npm ci is still installing the packages. It goes on, so try again in a minute.")
	}
}

func packageFiles(tree agentdir.Tree) (paths []string, files map[string][]byte, err error) {
	lock, err := tree.Read("package-lock.json")
	if err != nil {
		return nil, nil, err
	}
	paths = append(localPackages(lock), "package.json", "package-lock.json", ".npmrc")
	slices.Sort(paths)
	files = map[string][]byte{}
	for _, f := range tree.Files() {
		if slices.ContainsFunc(paths, func(p string) bool { return f.Path == p || strings.HasPrefix(f.Path, p+"/") }) {
			if files[f.Path], err = tree.Read(f.Path); err != nil {
				return nil, nil, err
			}
		}
	}
	return paths, files, nil
}

func localPackages(lock []byte) []string {
	var l struct {
		Packages map[string]struct {
			Resolved string `json:"resolved"`
			Link     bool   `json:"link"`
		} `json:"packages"`
	}
	if json.Unmarshal(lock, &l) != nil {
		return nil
	}
	var out []string
	for _, p := range l.Packages {
		if file, ok := strings.CutPrefix(p.Resolved, "file:"); ok || p.Link {
			out = append(out, path.Clean(file))
		}
	}
	return out
}

func (h *Host) install(dir string, files map[string][]byte, env []string) error {
	marker := filepath.Join(dir, installed)
	if _, err := os.Stat(marker); h.touch(dir) && err == nil {
		return nil
	}
	if err := h.lay(dir, files); err != nil {
		return fmt.Errorf("the packages cannot be put in place: %w", err)
	}
	if err := h.npm(dir, env); err != nil {
		os.RemoveAll(dir)
		return err
	}
	if err := h.seal(dir); err != nil {
		return fmt.Errorf("the packages cannot be put in place: %w", err)
	}
	h.spawn(h.removeUnused)
	return os.WriteFile(marker, nil, 0o644)
}

func (h *Host) lay(dir string, files map[string][]byte) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := h.o.User.Chown(dir); err != nil {
		return err
	}
	return h.o.User.Do(func() error {
		for p, b := range files {
			file := filepath.Join(dir, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(file, b, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
}

func (h *Host) npm(dir string, env []string) error {
	npm, err := lookPath("npm", env)
	if err != nil {
		return errors.New("npm packages need npm, and there is no npm on the PATH of this sandbox. Install it, or put it on the PATH")
	}
	ctx, cancel := context.WithTimeout(h.ctx, installLimit)
	defer cancel()
	output := &program.Tail{Limit: installText}
	cmd := program.Command(ctx, npm, "ci", "--no-audit", "--no-fund", "--no-update-notifier", "--loglevel=error",
		"--fetch-retry-mintimeout=1000", "--fetch-retry-maxtimeout=5000")
	cmd.Dir, cmd.Env = dir, append(slices.Clone(env), "PWD="+dir)
	cmd.Stdout, cmd.Stderr = output, output
	h.o.User.Cmd(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("npm ci: %w", err)
	}
	err = cmd.Wait()
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		fmt.Fprintf(output, "it did not finish in %s", seconds(installLimit))
	case output.String() == "":
		fmt.Fprint(output, err)
	}
	// The name of the log is a new one each time, and an error that changes is news.
	why, _, _ := strings.Cut(output.String(), "npm error A complete log of this run")
	return errors.New(h.mask("npm ci failed: " + strings.TrimSpace(why)))
}

func (h *Host) seal(dir string) error {
	if !h.o.User.Switch {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := root.Lchown(p, 0, 0); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil || d.Type() == fs.ModeSymlink {
			return err
		}
		owner := info.Mode().Perm() & 0o700
		return root.Chmod(p, owner|(owner&0o500)>>3|(owner&0o500)>>6)
	})
}
