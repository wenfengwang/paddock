// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	"go.paddockai.dev/agentsdk/types"
)

func TestHarnessCapabilityTables(t *testing.T) {
	want := map[string]func(types.Capabilities) bool{
		"deliverIntoRunningTurn": func(c types.Capabilities) bool { return c.DeliverIntoRunningTurn },
		"childThreads":           func(c types.Capabilities) bool { return c.ChildThreads },
		"harnessTurns":           func(c types.Capabilities) bool { return c.HarnessTurns },
		"tasks":                  func(c types.Capabilities) bool { return c.Tasks },
	}
	capsType := reflect.TypeFor[types.Capabilities]()
	for i := range capsType.NumField() {
		f := capsType.Field(i)
		if f.Type.Kind() != reflect.Bool {
			continue
		}
		if _, ok := want[strings.ToLower(f.Name[:1])+f.Name[1:]]; !ok {
			t.Errorf("Capabilities.%s has no row in the capability tables", f.Name)
		}
	}
	for _, path := range []string{"../../docs/concepts.mdx", "../../design/spec/261-core-model.md"} {
		page, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for _, line := range strings.Split(string(page), "\n") {
			if strings.HasPrefix(line, "| Capability | What it means |") {
				cols = strings.Split(line, "|")[3:]
			}
		}
		if len(cols) < len(harnesses.All) {
			t.Fatalf("%s: no capability table", path)
		}
		for i, h := range harnesses.All {
			if !strings.Contains(cols[i], "`"+string(h)+"`") {
				t.Fatalf("%s: column %d is %q, want harness %s", path, i+3, cols[i], h)
			}
		}
		for name, field := range want {
			row := regexp.MustCompile("(?m)^\\| `" + name + "` \\|.*$").FindString(string(page))
			if row == "" {
				t.Errorf("%s: no row for %s", path, name)
				continue
			}
			cells := strings.Split(row, "|")[3:]
			for i, h := range harnesses.All {
				caps, err := harnesses.Capabilities(h)
				if err != nil {
					t.Fatal(err)
				}
				got := strings.TrimSpace(cells[i])
				exp := "no"
				if field(caps) {
					exp = "yes"
				}
				if got != exp {
					t.Errorf("%s: %s for %s is %q, want %q", path, name, h, got, exp)
				}
			}
		}
	}
}
