// SPDX-License-Identifier: AGPL-3.0-only

package byterange

import (
	"strconv"
	"strings"
)

type Range struct {
	Offset, Length int64
}

func Parse(h string, size int64) (r Range, ranged bool, satisfiable bool) {
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return Range{}, false, true
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return Range{}, false, true
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return Range{}, false, true
		}
		if n == 0 || size == 0 {
			return Range{}, true, false
		}
		n = min(n, size)
		return Range{Offset: size - n, Length: n}, true, true
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return Range{}, false, true
	}
	end := size - 1
	if last != "" {
		if end, err = strconv.ParseInt(last, 10, 64); err != nil || end < start {
			return Range{}, false, true
		}
		end = min(end, size-1)
	}
	if start >= size {
		return Range{}, true, false
	}
	return Range{Offset: start, Length: end - start + 1}, true, true
}
