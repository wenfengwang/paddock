// SPDX-License-Identifier: Apache-2.0

// Package local provides file, search and Bash tools for a harness session.
package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"go.paddockai.dev/harness/core"
)

// Tools runs local commands and tracks the files read by one thread.
// The working directory is not a sandbox: absolute paths and Bash have the caller's access.
type Tools struct {
	dir   string
	env   []string
	reads map[string][sha256.Size]byte
}

// New uses the absolute working directory dir and a copy of the complete
// environment for Bash. A nil env does not inherit the process environment.
func New(dir string, env []string) *Tools {
	return &Tools{dir: dir, env: append([]string{}, env...), reads: make(map[string][sha256.Size]byte)}
}

// NewThread shares the directory and command environment, but not earlier reads.
func (s *Tools) NewThread() core.Tools {
	return New(s.dir, s.env)
}

func (s *Tools) check() error {
	if !filepath.IsAbs(s.dir) {
		return fmt.Errorf("local tools require an absolute working directory")
	}
	return nil
}

func (s *Tools) path(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(s.dir, name)
}

// Definitions describes the tools, omitting Bash's background option when foregroundOnly is set.
func (s *Tools) Definitions(foregroundOnly bool) []core.Definition {
	description := "Run a Bash command and return combined stdout and stderr. Timeout in milliseconds, default 120000, maximum 600000."
	options := map[string]string{"timeout": "integer"}
	if !foregroundOnly {
		description += " Set run_in_background to true to return a task ID immediately and allow a timeout up to 86400000 ms."
		options["run_in_background"] = "boolean"
	}
	return []core.Definition{
		function("Read", "Read a text file with line numbers. Optional offset (first line is 1) and limit count lines.", []string{"file_path"}, map[string]string{"offset": "integer", "limit": "integer"}),
		function("Write", "Write a text file, creating parent directories. Read an existing file first. Follows symlinks and rejects dangling links.", []string{"file_path", "content"}, nil),
		function("Edit", "Replace exact text in a previously read file, following symlinks. old_string must be unique unless replace_all is true.", []string{"file_path", "old_string", "new_string"}, map[string]string{"replace_all": "boolean"}),
		function("Grep", "Search a file or directory recursively for a Go regular expression. Returns path:line:text. Defaults to the current directory.", []string{"pattern"}, map[string]string{"path": "string"}),
		function("Glob", "List matching files under path (default current directory). Use *.go or **/*.go for recursive matches.", []string{"pattern"}, map[string]string{"path": "string"}),
		function("Bash", description, []string{"command"}, options),
	}
}

func function(name, description string, required []string, optional map[string]string) core.Definition {
	properties := map[string]any{}
	for _, key := range required {
		properties[key] = map[string]string{"type": "string"}
	}
	for key, kind := range optional {
		properties[key] = map[string]string{"type": kind}
	}
	parameters, _ := json.Marshal(map[string]any{
		"type": "object", "properties": properties, "required": required, "additionalProperties": false,
	})
	return core.Definition{Name: name, Description: description, Parameters: parameters}
}

// Run executes one file or search tool. Bash runs through StartShell.
func (s *Tools) Run(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	switch name {
	case "Read", "Write", "Edit":
		return s.file(ctx, name, args)
	case "Grep", "Glob":
		return s.search(ctx, name, args)
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func decode(args json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return nil
}

const maxOutput = 64 << 10

type output struct {
	buf       bytes.Buffer
	truncated bool
}

func (o *output) Write(p []byte) (int, error) {
	n := min(len(p), maxOutput-o.buf.Len())
	o.buf.Write(p[:n])
	o.truncated = o.truncated || n < len(p)
	return len(p), nil
}

func (o *output) String() string {
	s := o.buf.String()
	if o.truncated {
		const marker = "\n[output truncated]"
		s = s[:min(len(s), maxOutput-len(marker))] + marker
	}
	return strings.ToValidUTF8(s, "?")
}
