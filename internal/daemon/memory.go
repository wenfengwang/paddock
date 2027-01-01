// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"go.paddockai.dev/agentsdk/harnesses"
)

const (
	maxMemoryIndexBytes = 32 << 10
	indexHeading        = "## ~/.paddock/memory/MEMORY.md"
)

func memoryFile(about, dir string, h harnesses.Harness, env map[string]string) []byte {
	if harnesses.LoadsMemory(h, env) {
		return []byte(about)
	}
	data, err := readUpTo(filepath.Join(dir, "MEMORY.md"), maxMemoryIndexBytes+1)
	if err == nil && len(data) > maxMemoryIndexBytes {
		data = cutIndex(data[:maxMemoryIndexBytes])
	}
	if err != nil || len(data) == 0 {
		return []byte(about)
	}
	b := bytes.NewBufferString(about + "\n" + indexHeading + "\n\n")
	b.Write(data)
	if !bytes.HasSuffix(data, []byte("\n")) {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func cutIndex(data []byte) []byte {
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		return data[:i+1]
	}
	for len(data) > 0 && !utf8.Valid(data) {
		data = data[:len(data)-1]
	}
	return data
}

func readUpTo(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, max))
}

func writeMemory(about, dir string, h harnesses.Harness, env map[string]string, home string) error {
	name, err := harnesses.MemoryFile(h)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(home, name), bytes.NewReader(memoryFile(about, dir, h, env)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}
