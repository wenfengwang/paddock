// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAWatchTellsOneThingOfEachPath(t *testing.T) {
	dir := t.TempDir()
	a, b, c, d := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c"), filepath.Join(dir, "d")
	must := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string) error { return os.WriteFile(path, []byte("x"), 0o644) }
	must(write(b), write(d))
	w, err := newWatcher(dir)
	must(err)
	defer w.close()

	must(write(a), write(a), os.Rename(b, c), write(d), os.Remove(d))
	start := time.Now()
	got, err := w.next()
	if want := []change{{a, "created", ""}, {b, "moved", c}, {d, "deleted", ""}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("changes %v, %v, want %v", got, err, want)
	}
	if took := time.Since(start); took < coalesce {
		t.Errorf("they came after %s, want %s", took, coalesce)
	}

	most, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	must(err)
	n, err := strconv.Atoi(strings.TrimSpace(string(most)))
	must(err)
	for i := range n + 1 {
		must(os.Chtimes([]string{a, c}[i%2], start, start))
	}
	must(os.Mkdir(d, 0o755))
	time.AfterFunc(time.Minute, w.close)
	for !slices.Equal(got, []change{{}}) {
		if got, err = w.next(); err != nil {
			t.Fatalf("no resync after more changes than the kernel keeps: %v", err)
		}
	}
	inside := filepath.Join(d, "inside")
	must(write(inside))
	if got, err = w.next(); err != nil || !slices.Equal(got, []change{{inside, "created", ""}}) {
		t.Errorf("in a directory that was made while changes got lost: %v, %v", got, err)
	}
}
