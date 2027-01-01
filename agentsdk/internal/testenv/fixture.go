// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"go.paddockai.dev/agentsdk/internal/fakeharness"
)

type Meta struct {
	Harness  string   `json:"harness"`
	Version  string   `json:"version"`
	Scenario string   `json:"scenario"`
	Prompts  []string `json:"prompts"`
}

type Recorded struct {
	Meta    Meta
	Traffic [][]fakeharness.TrafficLine
	Home    map[string][]byte
	Deltas  DeltaCodec
}

func WriteFixture(dir string, rec Recorded, s *Scrubber) error {
	files := map[string][]byte{}
	meta, err := json.MarshalIndent(rec.Meta, "", "  ")
	if err != nil {
		return fmt.Errorf("testenv: encode meta.json: %w", err)
	}
	files["meta.json"] = append(s.Scrub(meta), '\n')
	for i, lines := range rec.Traffic {
		if rec.Deltas != nil {
			if lines, err = ScrubStreams(lines, rec.Deltas, s); err != nil {
				return err
			}
		}
		var buf bytes.Buffer
		for _, l := range lines {
			l.Line = s.Scrub(l.Line)
			data, err := json.Marshal(l)
			if err != nil {
				return fmt.Errorf("testenv: encode traffic: %w", err)
			}
			buf.Write(data)
			buf.WriteByte('\n')
		}
		files[fmt.Sprintf("traffic-%d.jsonl", i+1)] = buf.Bytes()
	}
	for name, data := range rec.Home {
		files[filepath.Join("home", s.ScrubPath(name))] = s.Scrub(data)
	}
	for name, data := range files {
		if err := s.Check([]byte(name)); err != nil {
			return fmt.Errorf("testenv: file name in %s: %w", dir, err)
		}
		if err := s.Check(data); err != nil {
			return fmt.Errorf("testenv: %s: %w", filepath.Join(dir, name), err)
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("testenv: write fixture: %w", err)
	}
	stale, _ := filepath.Glob(filepath.Join(dir, "traffic-*.jsonl"))
	stale = append(stale, filepath.Join(dir, "home"), filepath.Join(dir, "meta.json"))
	for _, path := range stale {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("testenv: write fixture: %w", err)
		}
	}
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("testenv: write fixture: %w", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return fmt.Errorf("testenv: write fixture: %w", err)
		}
	}
	return nil
}

func ReadFixture(dir string) (Recorded, error) {
	var rec Recorded
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return rec, fmt.Errorf("testenv: read fixture: %w", err)
	}
	if err := json.Unmarshal(data, &rec.Meta); err != nil {
		return rec, fmt.Errorf("testenv: parse %s/meta.json: %w", dir, err)
	}
	for n := 1; ; n++ {
		path := filepath.Join(dir, fmt.Sprintf("traffic-%d.jsonl", n))
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			break
		}
		lines, err := fakeharness.ReadTraffic(path)
		if err != nil {
			return rec, err
		}
		rec.Traffic = append(rec.Traffic, lines)
	}
	rec.Home = map[string][]byte{}
	home := filepath.Join(dir, "home")
	err = filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == home {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		rec.Home[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		return rec, fmt.Errorf("testenv: read %s: %w", home, err)
	}
	return rec, nil
}

func CopyHome(t testing.TB, fixtureDir, dst string, values map[string]string) {
	t.Helper()
	rec, err := ReadFixture(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range rec.Home {
		path := filepath.Join(dst, Substitute(name, values))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(Substitute(string(data), values)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
