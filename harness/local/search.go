// SPDX-License-Identifier: Apache-2.0

package local

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

func (s *Tools) search(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var in struct{ Path, Pattern string }
	if err := decode(args, &in); err != nil {
		return "", err
	}
	if in.Pattern == "" {
		return "", fmt.Errorf("pattern is required")
	}
	if in.Path == "" {
		in.Path = "."
	}
	var re *regexp.Regexp
	var glob []string
	if name == "Grep" {
		var err error
		re, err = regexp.Compile(in.Pattern)
		if err != nil {
			return "", fmt.Errorf("invalid regular expression: %w", err)
		}
	} else {
		if _, err := filepath.Match(in.Pattern, ""); err != nil {
			return "", fmt.Errorf("invalid glob: %w", err)
		}
		glob = strings.Split(strings.TrimPrefix(in.Pattern, "./"), "/")
		if len(glob) == 1 {
			glob = []string{"**", glob[0]}
		}
	}
	var out output
	root := s.path(in.Path)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if out.truncated {
			return fs.SkipAll
		}
		if d.IsDir() && d.Name() == ".git" && path != root {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		label := filepath.Join(in.Path, rel)
		if re != nil {
			return grep(ctx, re, path, label, &out)
		}
		if match(glob, rel) {
			fmt.Fprintln(&out, label)
		}
		return nil
	})
	if err != nil {
		return out.String(), fmt.Errorf("search %s: %w", in.Path, err)
	}
	return out.String(), nil
}

func match(glob []string, path string) bool {
	parts := strings.Split(path, "/")
	matched := make([]bool, len(parts)+1)
	matched[0] = true
	for _, pattern := range glob {
		if pattern == "**" {
			for i := range parts {
				matched[i+1] = matched[i+1] || matched[i]
			}
			continue
		}
		for i := len(parts) - 1; i >= 0; i-- {
			ok, _ := filepath.Match(pattern, parts[i])
			matched[i+1] = matched[i] && ok
		}
		matched[0] = false
	}
	return matched[len(parts)]
}

func grep(ctx context.Context, re *regexp.Regexp, path, label string, out *output) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(nil, maxFile)
	for line := 1; s.Scan(); line++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if bytes.IndexByte(s.Bytes(), 0) >= 0 {
			break
		}
		if re.Match(s.Bytes()) {
			fmt.Fprintf(out, "%s:%d:%s\n", label, line, s.Bytes())
			if out.truncated {
				break
			}
		}
	}
	return s.Err()
}
