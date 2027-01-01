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
	promptChange = "When someone tells you how to work from now on, or you need a tool you do not have, edit it and commit in the same turn: a reply alone changes only this conversation. `~/.paddock/README.md` says what goes where."
	promptLocked = "The developer has turned off self-changes: commits there are refused, and what differs from `origin/main` has no effect."
)

func Prompt(selfEdit bool) string {
	if selfEdit {
		return prompt
	}
	return strings.Replace(prompt, promptChange, promptLocked, 1)
}
