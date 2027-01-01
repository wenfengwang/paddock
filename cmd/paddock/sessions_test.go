// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"
)

func TestMetadataCell(t *testing.T) {
	cases := []struct {
		md   map[string]any
		want string
	}{
		{nil, "-"},
		{map[string]any{}, "-"},
		{map[string]any{"title": "Fix login"}, `{"title":"Fix login"}`},
		{map[string]any{"team": "a", "pinned": true, "n": 7}, `{"n":7,"pinned":true,"team":"a"}`},
		{map[string]any{"q": "a<b&c"}, `{"q":"a<b&c"}`},
		{map[string]any{"k": strings.Repeat("标题", 30)}, `{"k":"` + strings.Repeat("标题", 19) + "标..."},
	}
	for _, c := range cases {
		if got := metadataCell(c.md); got != c.want {
			t.Errorf("metadataCell(%v) = %q, want %q", c.md, got, c.want)
		}
	}
}
