// SPDX-License-Identifier: AGPL-3.0-only

package docstest

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// usageLine matches a command line of `paddock help`, such as
// "  paddock templates create DIR [--message TEXT] [--project PROJECT] [--json]".
var usageLine = regexp.MustCompile(`(?m)^  (paddock .+)$`)

// TestCLIPageListsEveryCommand checks that platform/cli.mdx documents every command
// that `paddock help` lists, so a coding agent reading llms.txt finds each one.
func TestCLIPageListsEveryCommand(t *testing.T) {
	help, err := exec.Command(buildCLI(t), "help").Output()
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile("../platform/cli.mdx")
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for _, row := range commandRow.FindAllStringSubmatch(string(page), -1) {
		for _, line := range expand(strings.ReplaceAll(row[1], `\|`, "|")) {
			documented[line] = true
		}
	}
	listed := usageLine.FindAllStringSubmatch(string(help), -1)
	if len(listed) < 70 {
		t.Fatalf("found %d commands in `paddock help`; the pattern no longer matches it", len(listed))
	}
	for _, m := range listed {
		if !documented[m[1]] && !strings.Contains(string(page), "`"+m[1]+"`") {
			t.Errorf("platform/cli.mdx does not document %q", m[1])
		}
	}
}
