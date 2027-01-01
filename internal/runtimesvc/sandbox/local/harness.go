// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock"
)

const (
	minNodeMajor = 22
	minNodeMinor = 19
)

var needNode = fmt.Sprintf("Node %d.%d or later", minNodeMajor, minNodeMinor)

type Harness struct {
	Name    string
	CLI     string
	Package string
	Version string
}

var known = []Harness{
	{Name: "claude-code", CLI: "claude", Package: "@anthropic-ai/claude-code"},
	{Name: "codex", CLI: "codex", Package: "@openai/codex"},
	{Name: "pi", CLI: "pi", Package: "@earendil-works/pi-coding-agent"},
}

func Pinned() ([]Harness, error) { return ParseVersions(paddock.HarnessVersions) }

func ParseVersions(data []byte) ([]Harness, error) {
	var versions map[string]string
	if err := json.Unmarshal(data, &versions); err != nil {
		return nil, fmt.Errorf("harness versions: %w", err)
	}
	out := slices.Clone(known)
	for i, h := range out {
		if out[i].Version = versions[h.CLI]; out[i].Version == "" {
			return nil, fmt.Errorf("harness versions: no version for %s", h.CLI)
		}
	}
	return out, nil
}

func (h Harness) Dir(home string) string {
	return filepath.Join(home, "harnesses", h.CLI+"@"+h.Version)
}

func (h Harness) BinDir(home string) string {
	return filepath.Join(h.Dir(home), "node_modules", ".bin")
}

func (h Harness) Bin(home string) string { return filepath.Join(h.BinDir(home), h.CLI) }

// Installer installs the harnesses with the programs on Path, or on the server's PATH.
type Installer struct {
	Home string
	Path string
}

func lookPath(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: %w", name, exec.ErrNotFound)
}

func (i *Installer) find(name, what string) (string, error) {
	p, err := lookPath(name, cmp.Or(i.Path, os.Getenv("PATH")))
	if err != nil {
		return "", fmt.Errorf("harness install: %s is required on PATH: %w", what, err)
	}
	return p, nil
}

func (i *Installer) run(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "OPENAI_") || strings.HasPrefix(k, "PADDOCK_") || strings.HasSuffix(k, "_API_KEY")
	})
	cmd.Env = append(cmd.Env, "PATH="+cmp.Or(i.Path, os.Getenv("PATH")), "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1", "PI_TELEMETRY=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func (i *Installer) CheckNode(ctx context.Context) error {
	node, err := i.find("node", needNode)
	if err != nil {
		return err
	}
	out, err := i.run(ctx, "", node, "--version")
	if err != nil {
		return fmt.Errorf("harness install: node --version: %w", err)
	}
	var major, minor int
	_, _ = fmt.Sscanf(strings.TrimPrefix(out, "v"), "%d.%d", &major, &minor)
	if major < minNodeMajor || major == minNodeMajor && minor < minNodeMinor {
		return fmt.Errorf("harness install: %s is required, found %q", needNode, out)
	}
	return nil
}

func (i *Installer) Installed(ctx context.Context, h Harness) error {
	bin := h.Bin(i.Home)
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("harness %s@%s: %w", h.CLI, h.Version, err)
	}
	out, err := i.run(ctx, "", bin, "--version")
	if err != nil {
		return fmt.Errorf("harness %s@%s: --version: %w", h.CLI, h.Version, err)
	}
	if !slices.Contains(strings.Fields(out), h.Version) {
		return fmt.Errorf("harness %s: --version reported %q, want %s", h.CLI, out, h.Version)
	}
	return nil
}

func (i *Installer) Install(ctx context.Context, h Harness) error {
	if i.Installed(ctx, h) == nil {
		return nil
	}
	if err := i.CheckNode(ctx); err != nil {
		return err
	}
	npm, err := i.find("npm", "npm")
	if err != nil {
		return err
	}
	dir := h.Dir(i.Home)
	if err = i.install(ctx, npm, h, dir); err == nil {
		err = i.Installed(ctx, h)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
	}
	return err
}

func (i *Installer) install(ctx context.Context, npm string, h Harness, dir string) error {
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o755)); err != nil {
		return fmt.Errorf("harness install %s: %w", h.CLI, err)
	}
	if out, err := i.run(ctx, dir, npm, "install", "--prefix", dir, "--no-save", "--no-audit", "--no-fund", h.Package+"@"+h.Version); err != nil {
		return fmt.Errorf("harness install %s: npm install: %w: %s", h.CLI, err, tail(out))
	}
	script := filepath.Join(dir, "node_modules", filepath.FromSlash(h.Package), "install.cjs")
	if _, err := os.Stat(script); err != nil {
		return nil
	}
	node, err := i.find("node", needNode)
	if err != nil {
		return err
	}
	if out, err := i.run(ctx, dir, node, script); err != nil {
		return fmt.Errorf("harness install %s: install.cjs: %w: %s", h.CLI, err, tail(out))
	}
	return nil
}

func (i *Installer) InstalledOf(ctx context.Context, hs []Harness) []Harness {
	return slices.DeleteFunc(slices.Clone(hs), func(h Harness) bool { return i.Installed(ctx, h) != nil })
}

func (i *Installer) PathDirs(installed []Harness) []string {
	var dirs []string
	for _, h := range installed {
		dirs = append(dirs, h.BinDir(i.Home))
	}
	if node, err := i.find("node", needNode); err == nil {
		dirs = append(dirs, filepath.Dir(node))
	}
	return dirs
}

func tail(s string) string { return s[max(0, len(s)-1024):] }

// FindDaemon looks for paddockd beside this program, and then on path.
func FindDaemon(getenv func(string) string, path string) (string, error) {
	if p := getenv("PADDOCK_DAEMON_BIN"); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("PADDOCK_DAEMON_BIN: %w", err)
		}
		return p, nil
	}
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	p, err := lookPath("paddockd", filepath.Dir(exe)+string(os.PathListSeparator)+path)
	if err != nil {
		return "", fmt.Errorf("paddockd not found: set PADDOCK_DAEMON_BIN, put it beside paddock, or on PATH: %w", err)
	}
	return p, nil
}
