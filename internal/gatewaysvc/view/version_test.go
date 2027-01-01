// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
)

const storedForm = "5 5d5d85d478aaf617bf9ea30cd782e110e0cfb2c109abbf35e92ddc24a9274b8c"

func TestTheStoredFormChangesOnlyWithItsVersion(t *testing.T) {
	h := sha256.New()
	for _, name := range []string{"cc", "codex", "pi", "threads"} {
		f := New("ses_1")
		for _, e := range load(t, name) {
			if f.Record(e); Place(e) != e.GetTurnId() {
				fmt.Fprintln(h, e.GetSeq(), Place(e))
			}
		}
		rows, err := f.Take()
		if err != nil || len(rows) < 3 {
			t.Fatalf("%s: %d rows, %v", name, len(rows), err)
		}
		slices.SortFunc(rows, func(a, b Row) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID)) })
		fmt.Fprintf(h, "%v\n", rows)
	}
	if got := fmt.Sprintf("%d %x", Version, h.Sum(nil)); got != storedForm {
		t.Fatalf("the recorded sessions are stored as %q, not as %q: another form needs another Version", got, storedForm)
	}
}
