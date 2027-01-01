// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"reflect"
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
	for _, table := range []struct {
		path, header string
		skip         int
		harness      map[harnesses.Harness]string
		row          map[string]string
	}{
		{
			path: "../../docs/concepts.mdx", header: "| | Claude Code |", skip: 2,
			harness: map[harnesses.Harness]string{"claude-code": "Claude Code", "codex": "Codex", "pi": "Pi", "native": "Paddock Harness"},
			row: map[string]string{
				"deliverIntoRunningTurn": "Take a message into a running turn",
				"childThreads":           "Subagents, as child threads",
				"harnessTurns":           "Start a turn by itself, such as when a task ends",
				"tasks":                  "Background tasks",
			},
		},
		{
			path: "../../design/spec/261-core-model.md", header: "| Capability | What it means |", skip: 3,
			harness: map[harnesses.Harness]string{"claude-code": "`claude-code`", "codex": "`codex`", "pi": "`pi`", "native": "`native`"},
			row: map[string]string{
				"deliverIntoRunningTurn": "`deliverIntoRunningTurn`",
				"childThreads":           "`childThreads`",
				"harnessTurns":           "`harnessTurns`",
				"tasks":                  "`tasks`",
			},
		},
	} {
		page, err := os.ReadFile(table.path)
		if err != nil {
			t.Fatal(err)
		}
		cells := func(prefix string) []string {
			for _, line := range strings.Split(string(page), "\n") {
				if strings.HasPrefix(line, prefix) {
					return strings.Split(line, "|")[table.skip:]
				}
			}
			return nil
		}
		cols := cells(table.header)
		if len(cols) < len(harnesses.All) {
			t.Fatalf("%s: no capability table", table.path)
		}
		for i, h := range harnesses.All {
			if name := table.harness[h]; name == "" || !strings.Contains(cols[i], name) {
				t.Fatalf("%s: column %d is %q, want harness %s", table.path, i, cols[i], h)
			}
		}
		for name, field := range want {
			row := cells("| " + table.row[name] + " |")
			if len(row) < len(harnesses.All) {
				t.Errorf("%s: no row for %s", table.path, name)
				continue
			}
			for i, h := range harnesses.All {
				caps, err := harnesses.Capabilities(h)
				if err != nil {
					t.Fatal(err)
				}
				exp := "no"
				if field(caps) {
					exp = "yes"
				}
				if got := strings.ToLower(strings.TrimSpace(row[i])); got != exp {
					t.Errorf("%s: %s for %s is %q, want %q", table.path, name, h, got, exp)
				}
			}
		}
	}
}
