// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrints(t *testing.T) {
	s := Secret{v: "sk-very-secret"}
	if s.Value() != "sk-very-secret" {
		t.Fatalf("Value = %q", s.Value())
	}
	var b strings.Builder
	slog.New(slog.NewJSONHandler(&b, nil)).Info("loaded", "key", s)
	for _, out := range []string{s.String(), fmt.Sprintf("%v %+v %#v %s", s, s, s, s), b.String()} {
		if strings.Contains(out, "sk-very-secret") {
			t.Fatalf("secret leaked: %s", out)
		}
	}
	if (Secret{}).Set() {
		t.Fatal("empty secret reports Set")
	}
}
