// SPDX-License-Identifier: AGPL-3.0-only

package docstest

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// designRef matches the repository's design references, such as 264 §3.2 or
// core 261 section 4.2, which mean nothing to a reader of the public API
// reference.
var designRef = regexp.MustCompile(`§|design/spec|\b\d{3} section \d`)

// TestOpenAPIHasNoDesignReferences keeps design references out of the API
// reference's text: every description and summary of the bundled document is
// shown on the documentation site.
func TestOpenAPIHasNoDesignReferences(t *testing.T) {
	data, err := os.ReadFile("../api-reference/openapi.json")
	if err != nil {
		t.Fatalf("read the API reference: %v", err)
	}
	for n, line := range strings.Split(string(data), "\n") {
		if m := designRef.FindString(line); m != "" {
			t.Errorf("api-reference/openapi.json:%d: design reference %q in %s; reword it in api/ and run scripts/gen.sh", n+1, m, strings.TrimSpace(line))
		}
	}
}
