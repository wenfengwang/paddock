// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const EgressPlaceholder = "placeholder"

var harnessBaseEnv = []string{"HOME", "USER", "LOGNAME", "PATH", "SHELL", "LANG", "TZ", "TMPDIR"}

func harnessEnviron(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && (slices.Contains(harnessBaseEnv, k) || strings.HasPrefix(k, "LC_") || slices.Contains(sandboxlayout.CAVariables, k)) {
			out = append(out, kv)
		}
	}
	return out
}

func RestrictEnv() error {
	keep := harnessEnviron(os.Environ())
	os.Clearenv()
	for _, kv := range keep {
		k, v, _ := strings.Cut(kv, "=")
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}
