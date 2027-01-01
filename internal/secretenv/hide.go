// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"maps"
	"slices"
	"strings"
)

const Redacted = "[redacted]"

// replace puts by[k] in the place of each k, the longest first.
func replace(s string, by map[string]string) string {
	pairs := make([]string, 0, 2*len(by))
	for _, k := range slices.SortedFunc(maps.Keys(by), func(a, b string) int { return len(b) - len(a) }) {
		pairs = append(pairs, k, by[k])
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

func (v Values) Redact(text string, hidden []string) string {
	by := map[string]string{}
	for _, value := range hidden {
		by[value] = Redacted
	}
	maps.Copy(by, v.mask)
	delete(by, "")
	return strings.ToValidUTF8(replace(text, by), "�")
}

func (v Values) ErrorText(text string, hidden []string) string {
	text = v.Redact(text, hidden)
	const limit = 4096
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit-len("…")], "") + "…"
	}
	return text
}
