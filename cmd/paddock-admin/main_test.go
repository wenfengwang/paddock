// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

func write(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const source = `{
  "other":{"models":{"ignored":{"modalities":{"input":["text"],"output":["text"]}}}},
  "vendor":{"id":"vendor","api_key":"private-test-value","models":{
    "beta":{"id":"beta","reasoning":true,"reasoning_options":[{"type":"toggle"},{"type":"effort","values":["low","medium","high"]}],"experimental":{"modes":{"flex":{},"ultrafast":{"cost":{}},"fast":{"body":{"value":"private-test-value"}}}},"limit":{"context":400,"input":300,"output":50},"modalities":{"input":["text","image"],"output":["text"]},"cost":{"input":1}},
    "alpha":{"id":"alpha","reasoning":false,"limit":{"context":500,"output":10},"modalities":{"input":["text"],"output":["text"]}},
    "new":{"id":"new","reasoning":true,"reasoning_options":[{"type":"budget_tokens"},{"type":"effort","values":["minimal","low","medium","high","xhigh"]}],"experimental":{"modes":{"fast":{}}},"modalities":{"input":["text"],"output":["text"]}},
    "retired":{"status":"deprecated","modalities":{"input":["text"],"output":["text"]}},
    "image":{"modalities":{"input":["text"],"output":["image"]}},
    "embedding":{"tool_call":false,"modalities":{"input":["text"],"output":["text"]}},
    "live":{"modalities":{"input":["text"],"output":["audio","text"]}},
    "audio":{"modalities":{"input":["audio"],"output":["text"]}}
  }}
}`

func TestSetBuildAndInstall(t *testing.T) {
	dir := t.TempDir()
	draft := write(t, filepath.Join(dir, "models.yaml"), `sources: {primary: vendor}
local:
  new: {provider: primary, context_window: 1, speeds: [fast]}
  beta: {max_output_tokens: 60, efforts: [minimal, high], default_effort: high}
  custom: {provider: primary, context_window: 1234, efforts: [], speeds: null}
exclude: {primary: [new]}
`)
	entry := write(t, filepath.Join(dir, "entry.yaml"), `provider: primary
max_input_tokens: 42
speeds: []`)
	if err := run([]string{"models", "set", "new", "--file", draft, "--from", entry}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	snapshot := write(t, filepath.Join(dir, "source.json"), source)
	out := filepath.Join(dir, "catalog.json")
	args := []string{"models", "build", "--file", draft, "--provider", "primary", "--provider", "unused", "--source", snapshot, "--out", out}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	got := read(t, out)
	if err := run(args); err != nil || !bytes.Equal(got, read(t, out)) {
		t.Fatalf("unstable output: %v", err)
	}
	if !json.Valid(got) || bytes.Contains(got, []byte("private-test-value")) || bytes.Contains(got, []byte("cost")) {
		t.Fatal("not a secret-free catalog")
	}
	file := "models:\n  providers: [{name: primary, kind: openai, api_key: unused}, {name: unused, kind: gemini, api_key: unused}]\n  catalog: " + string(got)
	f, ps := config.Parse([]byte(file), 0)
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	d := modelcatalog.FromFile(f.Models)
	if ps := d.Providers(); len(ps) != 1 || !slices.Equal(ps[0].Models, []string{"alpha", "beta", "custom"}) {
		t.Fatalf("ordered bindings: %v", ps)
	}
	if m, ok := d.Lookup("new"); !ok || !slices.Equal(m.Efforts, []string{"minimal", "low", "medium", "high", "xhigh"}) || m.MaxInputTokens != 42 || m.ContextWindow != 0 || m.Speeds == nil || len(m.Speeds) != 0 {
		t.Fatalf("replacement lost facts or retained an old field: %+v", m)
	}
	if m, _ := d.Lookup("beta"); !slices.Equal(m.Speeds, []string{"standard", "fast", "ultrafast"}) || m.ContextWindow != 400 || m.MaxInputTokens != 300 || m.MaxOutputTokens != 60 || m.DefaultEffort != "high" || !slices.Equal(m.Efforts, []string{"minimal", "high"}) {
		t.Fatalf("partial override: %+v", m)
	}
	if m, _ := d.Lookup("alpha"); m.MaxInputTokens != 0 || m.Reasoning == nil || *m.Reasoning {
		t.Fatalf("invented input limit or lost reasoning fact: %+v", m)
	}
	if m, _ := d.Lookup("custom"); m.Efforts == nil || m.Speeds != nil {
		t.Fatalf("lost empty/unknown distinction: %+v", m)
	}
	if len(f.Models.Catalog) != 4 {
		t.Fatalf("unexpected models: %v", f.Models.Catalog)
	}
}

func TestBuildLocalAndEmptyCatalog(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "catalog.json")
	for _, in := range []string{"{}", "local: {only: {context_window: 101}}", "local: {budget: {reasoning: true, efforts: []}}"} {
		draft := write(t, filepath.Join(dir, "models.yaml"), in)
		if err := run([]string{"models", "build", "--file", draft, "--out", out}); err != nil {
			t.Fatal(err)
		}
		if b := read(t, out); !json.Valid(b) || bytes.Contains(b, []byte("provider")) || (in == "{}" && string(bytes.TrimSpace(b)) != "{}") {
			t.Fatalf("unexpected facts: %s", b)
		}
	}
}

func TestBuildFailuresKeepPreviousCatalog(t *testing.T) {
	const binding = "sources: {a: vendor}"
	for _, tc := range []struct{ draft, snapshot, path string }{
		{binding, "", "--source"},
		{binding, "{", "source"},
		{binding, "{}", "vendor"},
		{binding, `{"vendor":{}}`, "vendor"},
		{binding, `{"vendor":{"models":{}}}`, "vendor"},
		{binding, `{"vendor":{},"vendor":{}}`, "vendor"},
		{binding, strings.Replace(source, `"modalities":{`, `"modalities":"private-test-value","bad":{`, 2), "modalities"},
		{binding, strings.Replace(source, `"limit":{`, `"limit":[],"bad":{`, 1), "limit"},
		{binding, strings.Replace(source, `"values":[`, `"values":true,"bad":[`, 1), "values"},
		{binding, strings.Replace(source, `"modes":{`, `"modes":false,"bad":{`, 1), "modes"},
		{binding, strings.Replace(source, `"input":300`, `"input":0`, 1), "beta.max_input_tokens"},
		{"sources: {a: vendor, b: vendor}", source, "a, b"},
		{binding + "\nlocal: {alpha: {provider: b}}", source, "alpha"},
		{"local: {x: {provider: missing}}", "", "x.provider"},
		{"exclude: {missing: [a]}", "", "exclude.missing"},
		{"exclude: {a: [x, x]}", "", "exclude.a[1]"},
		{"sources: {missing: vendor}", source, "sources.missing"},
		{"local: {x: {}, x: {}}", "", `"x" already defined`},
		{"sources: {a: vendor, a: second}", source, `"a" already defined`},
		{"local: {x: {context_window: 0}}", "", "x.context_window"},
		{"local: {x: {reasoning: false, efforts: [high]}}", "", "x.reasoning"},
		{"local: {x: {efforts: [], default_effort: low}}", "", "x.default_effort"},
		{"local: {x: {api_key: private-test-value}}", "", "x.api_key"},
		{"local: {x: {base_url: private-test-value}}", "", "x.base_url"},
		{"local: {x: {max_output_tokens: private-test-value}}", "", "x.max_output_tokens"},
		{"local: {x: {provider: a, kind: gemini}}", "", "x.kind"},
		{"local: {x: {efforts: [low, low]}}", "", "x.efforts"},
		{"providers: [{api_key: private-test-value}]", "", "providers"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			dir := t.TempDir()
			out := write(t, filepath.Join(dir, "output"), "previous")
			draft := write(t, filepath.Join(dir, "draft"), tc.draft)
			args := []string{"models", "build", "--file", draft, "--out", out, "--provider", "a", "--provider", "b"}
			if tc.snapshot != "" {
				args = append(args, "--source", write(t, filepath.Join(dir, "source"), tc.snapshot))
			}
			err := run(args)
			if err == nil {
				t.Fatal("built a catalog")
			}
			if msg := strings.ReplaceAll(err.Error(), dir, ""); !strings.Contains(msg, tc.path) || strings.Contains(msg, "private-test-value") {
				t.Fatalf("expected a redacted diagnostic at %s, got %v", tc.path, msg)
			}
			if string(read(t, out)) != "previous" || string(read(t, draft)) != tc.draft {
				t.Fatal("overwrote an input or the previous output")
			}
		})
	}
}

func TestSetValidatesBeforeReplacement(t *testing.T) {
	dir := t.TempDir()
	draft := write(t, filepath.Join(dir, "draft"), "{}")
	for _, invalid := range []string{"api_key: private-test-value", "context_window: 0", "provider: a\nprovider: b", "efforts: [low]\ndefault_effort: high"} {
		entry := write(t, filepath.Join(dir, "entry"), invalid)
		err := run([]string{"models", "set", "x", "--file", draft, "--from", entry})
		if err == nil || strings.Contains(err.Error(), "private-test-value") || string(read(t, draft)) != "{}" {
			t.Fatalf("invalid entry: %v", err)
		}
	}
}

func TestBuildFromDistributedDraft(t *testing.T) {
	dir := t.TempDir()
	input := read(t, filepath.Join("..", "..", "internal", "modelcatalog", "paddock-models.yaml"))
	draft := write(t, filepath.Join(dir, "draft"), string(input))
	out := filepath.Join(dir, "catalog.json")
	if err := run([]string{"models", "build", "--file", draft, "--out", out}); err != nil {
		t.Fatal(err)
	}
	var facts map[string]map[string]any
	if err := json.Unmarshal(read(t, out), &facts); err != nil {
		t.Fatal(err)
	}
	if len(facts) != 14 {
		t.Fatalf("initial facts = %d", len(facts))
	}
	for _, m := range facts {
		if _, ok := m["provider"]; ok {
			t.Fatal("draft defines a deployment policy")
		}
	}
	for _, id := range slices.Sorted(maps.Keys(facts)) {
		if id == "gpt-5.5" {
			continue
		}
		m := facts[id]
		m["provider"] = "primary"
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		entry := write(t, filepath.Join(dir, "entry"), string(b))
		if err := run([]string{"models", "set", id, "--file", draft, "--from", entry}); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"models", "build", "--file", draft, "--provider", "primary", "--out", out}); err != nil {
		t.Fatal(err)
	}
	f, ps := config.Parse([]byte("models:\n  providers: [{name: primary, kind: openai, api_key: synthetic}]\n  catalog: "+string(read(t, out))), 0)
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	catalog := modelcatalog.FromFile(f.Models)
	ordered := catalog.Providers()[0].Models
	if len(ordered) != len(facts)-1 || !slices.IsSorted(ordered) || slices.Contains(ordered, "gpt-5.5") {
		t.Fatalf("ids out of order or a facts-only route opened: %v", ordered)
	}
	if edited := string(read(t, draft)); strings.Index(edited, "claude-opus-5-5") > strings.Index(edited, "claude-haiku-5-5") {
		t.Fatalf("set reordered the draft:\n%s", edited)
	}
	if m, ok := catalog.Lookup("gpt-5.5"); !ok || m.ContextWindow != 1050000 {
		t.Fatal("lost unbound facts")
	}
}

func TestBuildCannotReplaceProtectedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged filesystem permissions")
	}
	live, work := t.TempDir(), t.TempDir()
	server := write(t, filepath.Join(live, config.FileName), "private-test-value")
	if err := os.Chmod(live, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(live, 0700) })
	draft := write(t, filepath.Join(work, "draft"), "local: {test: {context_window: 100}}")
	args := []string{"models", "build", "--file", draft, "--out", filepath.Join(work, "catalog.json")}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	args[len(args)-1] = server
	if err := run(args); err == nil || string(read(t, server)) != "private-test-value" {
		t.Fatal("unprivileged build installed configuration")
	}
}

func TestBuildRejectsInvalidArguments(t *testing.T) {
	dir := t.TempDir()
	draft := write(t, filepath.Join(dir, "draft"), "{}")
	args := []string{"models", "build", "--file", draft, "--out", filepath.Join(dir, "output")}
	for _, tc := range [][]string{{"--provider", "bad name"}, {"--provider", "x", "--provider", "x"}, {"--source", filepath.Join(dir, "missing")}, {"--out", draft}} {
		if err := run(append(args, tc...)); err == nil {
			t.Fatalf("accepted invalid options %v", tc)
		}
	}
}
