// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"os"
	"strings"
	"testing"
)

func TestTextsAreTheSpecs(t *testing.T) {
	b, err := os.ReadFile("../../design/spec/351-agent-directory.md")
	if err != nil {
		t.Fatal(err)
	}
	spec := string(b)
	if !strings.Contains(spec, "````markdown\n"+Readme+"````\n") {
		t.Error("readme.md is not section 2.5 of the spec")
	}
	if !strings.Contains(spec, "```text\n"+Prompt(true)+"```\n") {
		t.Error("prompt.md is not section 2.4 of the spec")
	}
	if !strings.Contains(spec, "`"+promptLocked+"`") {
		t.Error("the text while self-changes are off is not section 2.4 of the spec")
	}
	locked := Prompt(false)
	if !strings.HasSuffix(locked, "carries over to the others. "+promptLocked+"\n") || strings.Contains(locked, "README.md") {
		t.Errorf("the prompt while self-changes are off reads %q", locked)
	}
}
