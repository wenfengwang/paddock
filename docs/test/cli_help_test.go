// SPDX-License-Identifier: AGPL-3.0-only

package docstest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var commandRow = regexp.MustCompile("(?m)^\\| `(paddock [^`]+)` \\|(.*)$")

var helpFlag = regexp.MustCompile(`(?m)^  (--?[a-z][a-z-]*)`)

var commandWord = regexp.MustCompile(`^[a-z][a-z-]*(\|[a-z][a-z-]*)*$`)

func expand(line string) []string {
	fields := strings.Fields(line)
	out := []string{""}
	for i, f := range fields {
		alts := []string{f}
		if i > 0 && commandWord.MatchString(f) && strings.Contains(f, "|") {
			alts = strings.Split(f, "|")
		}
		var next []string
		for _, o := range out {
			for _, a := range alts {
				next = append(next, strings.TrimSpace(o+" "+a))
			}
		}
		out = next
	}
	return out
}

func buildCLI(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the CLI")
	}
	bin := filepath.Join(t.TempDir(), "paddock")
	build := exec.Command("go", "build", "-o", bin, "./cmd/paddock")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the CLI: %v\n%s", err, out)
	}
	return bin
}

func TestCLIPageMatchesHelp(t *testing.T) {
	bin := buildCLI(t)
	page, err := os.ReadFile("../platform/cli.mdx")
	if err != nil {
		t.Fatal(err)
	}
	rows := commandRow.FindAllStringSubmatch(string(page), -1)
	if len(rows) < 40 {
		t.Fatalf("found %d command rows in platform/cli.mdx; the pattern no longer matches them", len(rows))
	}
	checked := 0
	for _, row := range rows {
		documented := strings.ReplaceAll(row[1], `\|`, "|")
		text := strings.ReplaceAll(row[0], `\|`, "|")
		if documented == "paddock version" {
			continue
		}
		for _, line := range expand(documented) {
			words := strings.Fields(line)[1:]
			var help string
			for n := min(3, len(words)); n > 0 && help == ""; n-- {
				name := strings.Join(words[:n], " ")
				if !commandWord.MatchString(strings.ReplaceAll(name, " ", "-")) {
					continue
				}
				var stdout bytes.Buffer
				cmd := exec.Command(bin, append(append([]string{}, words[:n]...), "--help")...)
				cmd.Stdout = &stdout
				cmd.Env = append(os.Environ(), "PADDOCK_CREDENTIAL=", "PADDOCK_BASE_URL=http://127.0.0.1:1")
				if cmd.Run() != nil {
					continue
				}
				if out := stdout.String(); strings.HasPrefix(out, "Usage: paddock "+name+" ") || strings.HasPrefix(out, "Usage: paddock "+name+"\n") {
					help = out
				}
			}
			if help == "" {
				t.Errorf("platform/cli.mdx documents %q, which no command's --help prints", line)
				continue
			}
			usageLine, _, _ := strings.Cut(help, "\n")
			if got := strings.TrimPrefix(usageLine, "Usage: "); got != line {
				t.Errorf("platform/cli.mdx documents\n  %s\nbut --help prints\n  %s", line, got)
			}
			for _, m := range helpFlag.FindAllStringSubmatch(help, -1) {
				if m[1] != "--local" && !regexp.MustCompile(`[\x60 \[(|]`+regexp.QuoteMeta(m[1])+`\b`).MatchString(text) {
					t.Errorf("platform/cli.mdx's row of %q does not name %s, which its --help lists", line, m[1])
				}
			}
			checked++
		}
	}
	t.Logf("checked %d commands against their --help", checked)
}
