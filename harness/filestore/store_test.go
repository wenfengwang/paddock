// SPDX-License-Identifier: Apache-2.0

package filestore

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestOpaqueKeysAndPrivateFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s := New(dir)
	ctx := t.Context()
	if _, err := s.Load(ctx, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing key: %v", err)
	}
	keys := []string{"state", "../state", "/state", "a/b", "a\x00b"}
	for i, key := range keys {
		if err := s.Save(ctx, key, []byte{0xff, 0, byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	for i, key := range keys {
		got, err := New(dir).Load(ctx, key)
		if err != nil || !bytes.Equal(got, []byte{0xff, 0, byte(i)}) {
			t.Fatalf("key %q: %x, %v", key, got, err)
		}
	}
	if d, err := os.Stat(dir); err != nil || d.Mode().Perm() != 0700 {
		t.Fatalf("store directory: %v, %v", d, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(keys) {
		t.Fatalf("store files: %v, %v", entries, err)
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			t.Fatalf("private file: %v, %v", info, err)
		}
	}
}

func TestCanceledSaveLeavesPreviousValue(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if err := s.Save(t.Context(), "state", []byte("original")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Save(ctx, "state", []byte("changed")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save: %v", err)
	}
	if _, err := s.Load(ctx, "state"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled load: %v", err)
	}
	if b, err := New(dir).Load(t.Context(), "state"); err != nil || string(b) != "original" {
		t.Fatalf("value after cancellation: %q, %v", b, err)
	}
}

func TestLoadConfinedToStore(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if err := s.Save(t.Context(), "key", nil); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("store files: %v, %v", entries, err)
	}
	path := filepath.Join(dir, entries[0].Name())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if data, err := s.Load(t.Context(), "key"); err == nil || data != nil {
		t.Fatal("read outside the store through a symlink")
	}
}

func TestAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	ctx := t.Context()
	a, b := bytes.Repeat([]byte("a"), 64<<10), bytes.Repeat([]byte("b"), 128<<10)
	if err := s.Save(ctx, "key", a); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, value := range [][]byte{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				if err := s.Save(ctx, "key", value); err != nil {
					t.Error(err)
					return
				}
				got, err := s.Load(ctx, "key")
				if err != nil || !bytes.Equal(got, a) && !bytes.Equal(got, b) {
					t.Errorf("partial value: %d bytes, %v", len(got), err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("left temporary files: %v, %v", entries, err)
	}
}
