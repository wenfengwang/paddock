// SPDX-License-Identifier: AGPL-3.0-only

package program

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Tail keeps the last Limit bytes of what is written to it.
type Tail struct {
	Limit int
	mu    sync.Mutex
	kept  []byte
	total int
}

func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total += len(p)
	t.kept = append(t.kept, p...)
	if over := len(t.kept) - t.Limit; over > t.Limit {
		t.kept = append(t.kept[:0], t.kept[over:]...)
	}
	return len(p), nil
}

func (t *Tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.kept[max(0, len(t.kept)-t.Limit):]
	left := t.total - len(b)
	if left == 0 {
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}
	for i := 0; i < utf8.UTFMax && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
		b, left = b[1:], left+1
	}
	return fmt.Sprintf("(the first %d bytes are left out)\n", left) + strings.ToValidUTF8(string(b), "\uFFFD")
}

// Since answers what was written after the first n bytes, as far as it is kept, and how many bytes there were in all.
func (t *Tail) Since(n int) ([]byte, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.kept[max(0, len(t.kept)-t.Limit, len(t.kept)-t.total+n):]), t.total
}
