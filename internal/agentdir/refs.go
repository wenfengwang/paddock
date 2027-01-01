// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"

	"github.com/wenfengwang/paddock/internal/secretenv"
)

var referenceRE = regexp.MustCompile(`\$\$\{|\$\{[^}]*\}?`)

func expand(s string, value func(kind, name string) string) (string, error) {
	var first error
	out := referenceRE.ReplaceAllStringFunc(s, func(ref string) string {
		if ref == "$${" {
			return "${"
		}
		body, closed := strings.CutSuffix(ref[2:], "}")
		if !closed {
			body = "…"
		}
		if kind, name, _ := strings.Cut(body, "."); (kind == "env" || kind == "secrets") && varRE.MatchString(name) {
			return value(kind, name)
		}
		first = cmp.Or(first, fmt.Errorf("has ${%s}, which is not ${secrets.NAME}. For a literal ${, write $${", body))
		return ""
	})
	if first != nil {
		return "", first
	}
	return out, nil
}

func hasReference(s string) bool {
	return strings.Contains(strings.ReplaceAll(s, "$${", " "), "${")
}

func placeholders(s string) string {
	out, err := expand(s, func(_, name string) string { return secretenv.Placeholder(name) })
	if err != nil {
		return s
	}
	return out
}

var escapeRE = regexp.MustCompile(`\$+\{(secrets\.[A-Za-z_]\w*\})?`)

func escaped(s string) string {
	return escapeRE.ReplaceAllStringFunc(s, func(found string) string {
		if strings.HasPrefix(found, "${secrets.") {
			return found
		}
		return strings.Replace(found, "${", "$${", 1)
	})
}
