// SPDX-License-Identifier: Apache-2.0

package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const maxFile = 8 << 20

var fileMu sync.Mutex

func (s *Tools) file(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var in struct {
		Path          string `json:"file_path"`
		Offset, Limit int
		Content       *string
		Old           string  `json:"old_string"`
		New           *string `json:"new_string"`
		All           bool    `json:"replace_all"`
	}
	in.Offset, in.Limit = 1, 2000
	if err := decode(args, &in); err != nil {
		return "", err
	}
	if in.Path == "" || in.Offset < 1 || in.Limit < 1 {
		return "", fmt.Errorf("file_path is required and offset and limit must be positive")
	}
	if name == "Edit" && (in.Old == "" || in.New == nil || in.Old == *in.New || strings.IndexByte(*in.New, 0) >= 0) {
		return "", fmt.Errorf("provide a nonempty old_string and different replacement text in new_string")
	}
	if name == "Write" && (in.Content == nil || len(*in.Content) > maxFile || strings.IndexByte(*in.Content, 0) >= 0) {
		return "", fmt.Errorf("content must be text of at most %d bytes", maxFile)
	}
	abs := s.path(in.Path)
	fileMu.Lock()
	defer fileMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(abs)
	if name == "Write" && errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return "", fmt.Errorf("create parent directories: %w", err)
		}
		return s.save(abs, nil, *in.Content)
	}
	if err != nil {
		return "", fmt.Errorf("resolve file links: %w", err)
	}
	flags := os.O_RDONLY
	if name != "Read" {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(path, flags|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("open file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return "", fmt.Errorf("expected a regular file of at most %d bytes", maxFile)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return "", fmt.Errorf("read file: %w", err)
	}
	if len(b) > maxFile || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return "", fmt.Errorf("expected a UTF-8 text file of at most %d bytes", maxFile)
	}
	sum := sha256.Sum256(b)
	if name == "Read" {
		var out output
		line := 0
		for text := range strings.Lines(string(b)) {
			line++
			if line < in.Offset {
				continue
			}
			if line-in.Offset >= in.Limit || out.truncated {
				break
			}
			fmt.Fprintf(&out, "%d\t%s", line, text)
		}
		s.reads[path] = sum
		return out.String(), nil
	}
	if last, ok := s.reads[path]; !ok || last != sum {
		return "", fmt.Errorf("file not read or changed since last read; use Read first")
	}
	if name == "Write" {
		return s.save(path, info, *in.Content)
	}
	text := string(b)
	n := strings.Count(text, in.Old)
	if n == 0 || n > 1 && !in.All {
		return "", fmt.Errorf("old_string matches %d times; provide a unique match or use replace_all", n)
	}
	if len(*in.New)-len(in.Old) > (maxFile-len(text))/n {
		return "", fmt.Errorf("edited file exceeds %d bytes", maxFile)
	}
	return s.save(path, info, strings.ReplaceAll(text, in.Old, *in.New))
}

func (s *Tools) save(path string, previous os.FileInfo, text string) (string, error) {
	mode := os.FileMode(0o644)
	if previous != nil {
		mode = 0o600
	}
	tmp := filepath.Join(filepath.Dir(path), ".paddock-"+rand.Text())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", fmt.Errorf("create temporary file: %w", err)
	}
	defer os.Remove(tmp)
	if _, err = f.WriteString(text); err == nil && previous != nil {
		err = f.Chmod(previous.Mode().Perm())
	}
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("write temporary file: %w", err)
	}
	if previous == nil {
		if err := os.Link(tmp, path); err != nil {
			return "", fmt.Errorf("create file: %w", err)
		}
		delete(s.reads, path)
	} else {
		current, err := os.Lstat(path)
		if err != nil {
			return "", fmt.Errorf("check file before replacement: %w", err)
		}
		if !os.SameFile(previous, current) || previous.Mode() != current.Mode() || previous.Size() != current.Size() || !previous.ModTime().Equal(current.ModTime()) {
			return "", fmt.Errorf("file changed during write; use Read first")
		}
		if err := os.Rename(tmp, path); err != nil {
			return "", fmt.Errorf("replace file: %w", err)
		}
		s.reads[path] = sha256.Sum256([]byte(text))
	}
	return fmt.Sprintf("Wrote %d bytes to %s", len(text), path), nil
}
