// SPDX-License-Identifier: Apache-2.0

// Package filestore stores a harness session's private state in a local directory.
package filestore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Store is a file-backed harness.Store. Keys are opaque, never paths.
type Store struct {
	dir string
}

// New uses dir for the session, creating it on the first save if necessary.
func New(dir string) *Store {
	return &Store{dir: dir}
}

// Path returns the file that holds key. Save replaces it and never changes it.
func (s *Store) Path(key string) string {
	return filepath.Join(s.dir, filename(key))
}

func filename(key string) string {
	return fmt.Sprintf(".harness-%x", sha256.Sum256([]byte(key)))
}

// Load reads a complete value, returning an error matching fs.ErrNotExist
// when the key is absent.
func (s *Store) Load(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenInRoot(s.dir, filename(key))
	if err != nil {
		return nil, fmt.Errorf("open harness state: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read harness state: %w", err)
	}
	return data, nil
}

// Save atomically replaces the key and syncs the file and its directory.
func (s *Store) Save(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return fmt.Errorf("create harness directory: %w", err)
	}
	dir, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("open harness directory: %w", err)
	}
	defer dir.Close()
	f, err := os.CreateTemp(s.dir, ".harness-*")
	if err != nil {
		return fmt.Errorf("create harness state: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write harness state: %w", err)
	}
	if err := os.Rename(f.Name(), s.Path(key)); err != nil {
		return fmt.Errorf("publish harness state: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync harness directory: %w", err)
	}
	return nil
}
