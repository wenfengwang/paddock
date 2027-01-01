// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	MaxFiles    = 10_000
	MaxBytes    = 100 << 20
	MaxEntries  = 100
	maxDocument = 256 << 10
	maxSkill    = 4 << 20
	maxEnvValue = 16 << 10
	maxProblems = 50
)

var (
	varRE        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretRE     = regexp.MustCompile(`\$\{\{?\s*secrets\.(\w+)`)
	entryModules = []string{".ts", ".mts", ".js", ".mjs"}
	modules      = append([]string{".cts", ".cjs"}, entryModules...)
)

var ownVars = map[string]bool{
	"ANTHROPIC_API_KEY": true, "ANTHROPIC_AUTH_TOKEN": true, "ANTHROPIC_BASE_URL": true,
	"ANTHROPIC_DEFAULT_HAIKU_MODEL": true, "OPENAI_API_KEY": true, "OPENAI_BASE_URL": true,
	"CLAUDE_CONFIG_DIR": true, "CODEX_HOME": true, "HOME": true, "PATH": true,
}

func ownVar(name string) bool {
	return ownVars[name] || strings.HasPrefix(name, "PADDOCK_")
}

func CheckVariable(at, name, value string) error {
	form, secret := schema().Defs["Variable"], secretRE.FindStringSubmatch(value)
	switch {
	case !form.Pattern.MatchString(name):
		return fmt.Errorf("%s has %s, but %s", at, quote(name), form.Rule)
	case ownVar(name):
		return fmt.Errorf("%s is %s, which paddock sets itself. Use another name", at, name)
	case len(value) > maxEnvValue:
		return fmt.Errorf("%s.%s is %s, more than the %s a value may be. Put it in a file", at, name, size(int64(len(value))), size(maxEnvValue))
	case secret != nil:
		return fmt.Errorf("%s.%s refers to the secret %s, but env holds plain text. Take it out: every secret is already an environment variable of its own name, here $%[3]s", at, name, secret[1])
	}
	return nil
}

var errServerURL = errors.New("must be an https URL, or an http URL of localhost, 127.0.0.1 or ::1")

func CheckServerURL(raw string) error {
	u, err := url.Parse(raw)
	here := err == nil && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
	if hasReference(raw) || err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" && here) {
		return nil
	}
	return errServerURL
}

func isModule(p string, extensions []string) bool {
	for _, e := range extensions {
		if strings.HasSuffix(p, e) && !strings.HasSuffix(p, ".d"+e) {
			return true
		}
	}
	return false
}

func usablePath(p string) bool {
	return p != "." && fs.ValidPath(p) && strings.IndexFunc(p, unicode.IsControl) < 0
}

func dotGit(name string) bool {
	name = strings.Map(func(r rune) rune {
		if r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	if i := strings.IndexAny(name, `:\`); i >= 0 {
		name = name[:i]
	}
	name = strings.TrimRight(name, " .")
	return name == ".git" || name == "git~1"
}

func ignored(p string) (string, bool) {
	parts := strings.Split(p, "/")
	for _, e := range Excluded {
		name, top := strings.CutPrefix(strings.TrimSuffix(e, "/"), "/")
		for i, part := range parts {
			if strings.EqualFold(part, name) {
				return path.Join(parts[:i+1]...), true
			}
			if top {
				break
			}
		}
	}
	return "", false
}

func quote(p string) string {
	if p == "" || strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) || r == ' ' || r == '"' || r == unicode.ReplacementChar }) {
		return strconv.Quote(p)
	}
	return p
}

func count(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func size(n int64) string {
	unit := "KiB"
	v := float64(n) / (1 << 10)
	if n >= 1<<20 {
		unit, v = "MiB", v/(1<<10)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") + " " + unit
}

func limited(problems []string) []string {
	if len(problems) <= maxProblems {
		return problems
	}
	return append(problems[:maxProblems:maxProblems], "and "+count(len(problems)-maxProblems)+" more problems like these.")
}
