// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import "testing"

func TestRedact(t *testing.T) {
	if got := (Values{}).Redact("a abc b abcd c abcdef", []string{"abc", "abcd", "abcdef", ""}); got != "a [redacted] b [redacted] c [redacted]" {
		t.Errorf("Redact = %q", got)
	}
}
