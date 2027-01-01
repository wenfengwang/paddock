// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

type Config struct {
	Model          string                    `json:"model"`
	Effort         string                    `json:"effort,omitempty"`
	Instructions   string                    `json:"instructions,omitempty"`
	ResumeID       string                    `json:"resumeId,omitempty"`
	BaseURL        string                    `json:"baseUrl"`
	Dir            string                    `json:"dir"`
	Home           string                    `json:"home,omitempty"`
	PermissionMode string                    `json:"permissionMode"`
	Token          string                    `json:"-"`
	Headers        map[string]string         `json:"headers,omitempty"`
	Models         map[string]core.ModelInfo `json:"models,omitempty"`
	Servers        []mcp.Server              `json:"servers,omitempty"`
	Skills         []core.Skill              `json:"skills,omitempty"`
	SkillDirs      []string                  `json:"skillDirs,omitempty"`
	Env            []string                  `json:"-"`
	Redact         func(string) string       `json:"-"`
}

func (cfg *Config) validate() error {
	if err := core.CheckModel(cfg.Models, cfg.Model, cfg.Effort); err != nil {
		return err
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("baseUrl must be an HTTP or HTTPS URL")
	}
	if cfg.Dir == "" {
		return errors.New("a working directory is required")
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("check working directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", dir)
	}
	servers := make(map[string]bool)
	for _, server := range cfg.Servers {
		if servers[server.Name] {
			return fmt.Errorf("duplicate MCP server name %q", server.Name)
		}
		servers[server.Name] = true
	}
	cfg.Dir = dir
	return nil
}

func sessionHome(home string) (string, error) {
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate user home: %w", err)
		}
		home = filepath.Join(user, ".paddock-harness")
	}
	path, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("resolve session home: %w", err)
	}
	return path, nil
}

func (cfg Config) toolEnv() []string {
	if cfg.Env != nil {
		return cfg.Env
	}
	env := []string{}
	for _, key := range []string{"PATH", "HOME", "USER", "LANG", "LC_ALL", "TMPDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (cfg Config) redactor() func(string) string {
	secrets := []string{cfg.Instructions, cfg.Token}
	for _, server := range cfg.Servers {
		secrets = append(secrets, server.Token)
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, secret := range secrets {
		if secret != "" {
			pairs = append(pairs, secret, "[redacted]")
		}
	}
	replace := strings.NewReplacer(pairs...)
	return func(text string) string {
		text = replace.Replace(text)
		if cfg.Redact != nil {
			text = cfg.Redact(text)
		}
		return text
	}
}

func (cfg Config) load(home string) (core.Config, []string, error) {
	c := core.Config{Model: cfg.Model, Effort: cfg.Effort, ResumeID: cfg.ResumeID, Redact: cfg.redactor()}
	c.Models = maps.Clone(cfg.Models)
	for id, info := range c.Models {
		info.Efforts = slices.Clone(info.Efforts)
		c.Models[id] = info
	}
	var prompt strings.Builder
	if cfg.Instructions == "" {
		prompt.WriteString("Use the available tools to complete the user's task and verify the result.")
	} else {
		prompt.WriteString(cfg.Instructions)
	}
	fmt.Fprintf(&prompt, "\n\nWorking directory: %s", cfg.Dir)
	var files []string
	for _, dir := range slices.Compact([]string{home, cfg.Dir}) {
		path := filepath.Join(dir, "AGENTS.md")
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return c, nil, fmt.Errorf("read instructions: %w", err)
		}
		fmt.Fprintf(&prompt, "\n\nInstructions from %s:\n%s", path, data)
		files = append(files, path)
	}
	c.Instructions = prompt.String()
	for _, skill := range cfg.Skills {
		skill.Files = maps.Clone(skill.Files)
		for name, data := range skill.Files {
			skill.Files[name] = slices.Clone(data)
		}
		c.Skills = append(c.Skills, skill)
	}
	for _, dir := range cfg.SkillDirs {
		if dir == "" {
			return c, nil, errors.New("empty skill directory")
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cfg.Dir, dir)
		}
		skill, err := loadSkill(dir)
		if err != nil {
			return c, nil, fmt.Errorf("load skill %s: %w", dir, err)
		}
		c.Skills = append(c.Skills, skill)
	}
	names := make(map[string]bool)
	for _, skill := range c.Skills {
		if names[skill.Name] {
			return c, nil, fmt.Errorf("duplicate skill name %q", skill.Name)
		}
		names[skill.Name] = true
	}
	return c, files, nil
}

func loadSkill(dir string) (core.Skill, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return core.Skill{}, fmt.Errorf("open skill directory: %w", err)
	}
	defer root.Close()
	info, err := root.Lstat("SKILL.md")
	if err != nil {
		return core.Skill{}, fmt.Errorf("locate SKILL.md: %w", err)
	}
	if !info.Mode().IsRegular() {
		return core.Skill{}, errors.New("SKILL.md must be a regular file")
	}
	files := make(map[string][]byte)
	tree := root.FS()
	err = fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		files[name], err = fs.ReadFile(tree, name)
		return err
	})
	if err != nil {
		return core.Skill{}, fmt.Errorf("read skill files: %w", err)
	}
	return core.Skill{Name: filepath.Base(dir), Files: files}, nil
}
