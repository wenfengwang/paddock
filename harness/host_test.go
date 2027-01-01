// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

func hostConfig(t *testing.T) Config {
	t.Helper()
	return Config{Model: "test", BaseURL: "http://127.0.0.1:1", PermissionMode: "bypass", Dir: t.TempDir(), Home: t.TempDir()}
}

func TestHostConfigJSON(t *testing.T) {
	cfg := hostConfig(t)
	cfg.ResumeID, cfg.Token = "conversation", "model-secret"
	cfg.Env = []string{"KEY=env-secret"}
	cfg.Redact = strings.ToUpper
	cfg.Servers = []mcp.Server{{Name: "test", Token: "mcp-secret"}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") {
		t.Fatal("process credentials crossed the wire")
	}
	for _, key := range []string{"model", "baseUrl", "resumeId", "permissionMode", "dir", "home", "servers"} {
		if !strings.Contains(string(data), `"`+key+`":`) {
			t.Errorf("missing JSON field %s", key)
		}
	}
}

func TestHostCanceledOpenStartsNothing(t *testing.T) {
	cfg := hostConfig(t)
	cfg.Servers = []mcp.Server{{Name: "test", Kind: "stdio", Command: "/bin/sh", Args: []string{"-c", "echo > started"}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Open(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled open: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, "started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("started a server")
	}
}

func TestHostRejectsBeforeDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted an endpoint before validating the session")
	}))
	defer server.Close()
	cfg := hostConfig(t)
	cfg.Servers = []mcp.Server{{Name: "test", Kind: "http", URL: server.URL}}
	cfg.BaseURL = server.URL
	if err := os.WriteFile(filepath.Join(cfg.Dir, "SKILL.md"), []byte("instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"missing permission": func(c *Config) { c.PermissionMode = "" },
		"unknown permission": func(c *Config) { c.PermissionMode = "auto" },
		"missing model":      func(c *Config) { c.Model = " " },
		"unsupported effort": func(c *Config) { c.Effort = "bad" },
		"missing endpoint":   func(c *Config) { c.BaseURL = "" },
		"invalid endpoint":   func(c *Config) { c.BaseURL = "not a URL" },
		"missing directory":  func(c *Config) { c.Dir = "" },
		"invalid directory":  func(c *Config) { c.Dir = filepath.Join(c.Dir, "missing") },
		"missing session":    func(c *Config) { c.ResumeID = "missing" },
		"duplicate servers":  func(c *Config) { c.Servers = append(c.Servers, c.Servers[0]) },
		"duplicate skills": func(c *Config) {
			c.Skills = []core.Skill{{Name: filepath.Base(c.Dir), Files: map[string][]byte{"SKILL.md": []byte("different")}}}
			c.SkillDirs = []string{c.Dir}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := cfg
			change(&c)
			s, err := Open(t.Context(), c)
			if err == nil {
				s.Close()
				t.Fatal("accepted invalid configuration")
			}
			if c.PermissionMode != "bypass" && !errors.Is(err, core.ErrRefused) {
				t.Fatalf("permission error: %v", err)
			}
			if c.ResumeID != "" && !errors.Is(err, core.ErrConversationLost) {
				t.Fatalf("resume error: %v", err)
			}
		})
	}
}

func TestHostCreatesHomeOnlyOnNewSessionBeforeMCP(t *testing.T) {
	cfg := hostConfig(t)
	cfg.Home = filepath.Join(cfg.Home, "new", "private")
	cfg.ResumeID = "absent"
	if _, err := Open(t.Context(), cfg); !errors.Is(err, core.ErrConversationLost) {
		t.Fatalf("resume missing state: %v", err)
	}
	if _, err := os.Stat(cfg.Home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume created the home: %v", err)
	}
	cfg.ResumeID = ""
	var seen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, err := os.Stat(cfg.Home)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Errorf("session home unavailable at discovery: %v, %v", info, err)
		}
		seen.Store(true)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	cfg.Servers = []mcp.Server{{Name: "test", Kind: "http", URL: server.URL}}
	s, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !seen.Load() {
		t.Fatal("no MCP discovery")
	}
}

func TestHostKeepsItsOwnConfiguration(t *testing.T) {
	cfg := hostConfig(t)
	cfg.Effort = "low"
	cfg.Models = map[string]core.ModelInfo{
		"test": {Efforts: []string{"low"}}, "other": {Efforts: []string{"high"}},
	}
	cfg.Home = cfg.Dir
	path := filepath.Join(cfg.Dir, "AGENTS.md")
	if err := os.WriteFile(path, []byte("Test instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg.Models["other"].Efforts[0] = "changed"
	delete(cfg.Models, "test")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if files := s.Files(); !slices.Equal(files, []string{path}) {
				t.Errorf("instruction paths: %v", files)
			} else {
				files[0] = "changed"
			}
			if err := errors.Join(s.Set("other", "high"), s.Set("test", "low")); err != nil {
				t.Errorf("model switch: %v", err)
			}
		}()
	}
	wg.Wait()
	if err := s.Set("other", "low"); err == nil || !strings.Contains(err.Error(), "effort") {
		t.Errorf("invalid effort: %v", err)
	}
	if snap, err := s.Snapshot(); err != nil || snap.ConversationID != "" || snap.Model != "test" || snap.Effort != "low" {
		t.Fatalf("a refused setting changed the session: %+v, %v", snap, err)
	}
}

func TestHostStoresUnderTheUsersHome(t *testing.T) {
	cfg, home := hostConfig(t), t.TempDir()
	t.Setenv("HOME", home)
	cfg.Home = ""
	s, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Start("", []core.Message{{Text: "hello"}}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ConversationFile(filepath.Join(home, ".paddock-harness"), snap.ConversationID)); err != nil {
		t.Fatalf("no saved conversation: %v", err)
	}
}
