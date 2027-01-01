// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	_ "embed"
	"strings"
)

const (
	FileName   = "paddock.yaml"
	ReadmeName = "README.md"
	Branch     = "main"
)

var Excluded = []string{"/README.md", "/status/", "/memory/", "/sessions/", "node_modules/"}

//go:embed readme.md
var Readme string

//go:embed prompt.md
var prompt string

const (
	promptChange = "To change how you work from now on, edit it and commit. `~/.paddock/README.md` says what goes where."
	promptLocked = "The developer has turned off self-changes: commits there are refused, and what differs from `origin/main` has no effect."
)

func Prompt(selfEdit bool) string {
	if selfEdit {
		return prompt
	}
	return strings.Replace(prompt, promptChange, promptLocked, 1)
}
