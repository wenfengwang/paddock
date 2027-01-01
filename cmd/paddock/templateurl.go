// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"go.paddockai.dev/paddock"
)

type templateURL struct{ repository, ref, dir string }

func parseTemplateURL(raw string) (templateURL, error) {
	bad := usageError(fmt.Sprintf("--url %q: want https://github.com/OWNER/REPO/tree/REF/DIR, a directory as GitHub shows it in the browser", raw))
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return templateURL{}, bad
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || len(parts) == 3 || len(parts) > 3 && parts[2] != "tree" {
		return templateURL{}, bad
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return templateURL{}, bad
		}
	}
	t := templateURL{repository: "https://github.com/" + parts[0] + "/" + strings.TrimSuffix(parts[1], ".git"), ref: "HEAD", dir: "."}
	if len(parts) > 3 {
		t.ref, t.dir = parts[3], cmp.Or(strings.Join(parts[4:], "/"), ".")
	}
	return t, nil
}

func (t templateURL) fetch(ctx context.Context, into string) (string, error) {
	steps := [][]string{{"init", "--quiet"}, {"remote", "add", "origin", t.repository}}
	if t.dir != "." {
		steps = append(steps, []string{"sparse-checkout", "set", "--", t.dir})
	}
	steps = append(steps, []string{"fetch", "--quiet", "--depth=1", "--filter=blob:none", "--", "origin", t.ref},
		[]string{"checkout", "--quiet", "FETCH_HEAD"})
	for _, args := range steps {
		git := exec.CommandContext(ctx, "git", append([]string{"-C", into}, args...)...)
		git.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
		if out, err := git.CombinedOutput(); errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("--url needs git on the PATH")
		} else if err != nil {
			return "", fmt.Errorf("fetch %s at %s: %s", t.repository, t.ref, cmp.Or(strings.TrimSpace(string(out)), err.Error()))
		}
	}
	root, err := filepath.EvalSymlinks(into)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(t.dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s has no directory %s at %s", t.repository, t.dir, t.ref)
	} else if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(root, dir); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s of %s is a link out of the repository", t.dir, t.repository)
	}
	return dir, nil
}

func (c *call) publishURL(raw string) (ref string, err error) {
	t, err := parseTemplateURL(raw)
	if err != nil {
		return "", err
	}
	into, err := os.MkdirTemp("", "paddock-template-")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(into)) }()
	dir, err := t.fetch(c.ctx, into)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(filepath.Join(dir, agentdir.FileName)); errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s has no paddock.yaml, so it is not a template", raw)
	}
	packed, err := c.packTemplate(dir, raw)
	if err != nil {
		return "", err
	}
	v, err := c.in.Templates.CreateVersion(c.ctx, packed.name, paddock.CreateVersionRequest{Bundle: packed.bundle, Message: raw})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s@%d", v.Version.Name, v.Version.Version), nil
}
