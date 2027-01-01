// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxErrorText = 16 << 10
	maxFirstLine = 1 << 10
)

type place struct {
	file         string
	line, column int64
}

func (p place) String() string { return fmt.Sprintf("%s:%d:%d", p.file, p.line, p.column) }

type failure struct {
	place
	text string
}

func (f *failure) line() string {
	first, _, _ := strings.Cut(f.text, "\n")
	first = strings.TrimPrefix(first, "Error: ")
	if f.file == "" {
		return first
	}
	return f.place.String() + " " + first
}

var does = map[string][3]string{
	"load": {"did not finish loading in %s", "never finishes loading: a top-level await waits for a promise that nothing settles", "while it was loading"},
	"run": {"ran for %s and was stopped. Work that takes longer belongs in a session",
		"never returned: it waits for a promise that nothing settles", "before it returned"},
	"open":  {"did not finish open in %s", "never finishes open: it waits for a promise that nothing settles", "during open"},
	"close": {"did not finish close in %s", "never finishes close: it waits for a promise that nothing settles", "during close"},
}

func (m *module) failure(op string, o outcome, limit time.Duration) *failure {
	say := func(format string, args ...any) *failure {
		return &failure{text: m.File + " " + fmt.Sprintf(format, args...)}
	}
	about := does[op]
	switch {
	case o.timeout:
		return say(about[0], seconds(limit))
	case o.result == nil:
		if strings.Contains(o.output, "JavaScript heap out of memory") {
			return say("ran out of memory %s", about[2])
		}
		if o.ended == "signal "+os.Kill.String() {
			return say("was killed %s. The sandbox is probably out of memory", about[2])
		}
		return say("ended with %s %s", o.ended, about[2])
	case o.Old != "":
		return &failure{text: fmt.Sprintf("inbox functions need Node %s or newer, and node is %s in this sandbox. Install a newer one", minNode, o.Old)}
	case o.Stuck:
		return say("%s", about[1])
	case o.Exited != nil:
		o.Exited.Text += " was called " + about[2]
		return m.thrown(o.Exited)
	case o.Problem != "":
		return say("%s", o.Problem)
	case o.Error != nil:
		return m.thrown(o.Error)
	}
	return nil
}

func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + " seconds"
}

func (m *module) thrown(t *thrown) *failure {
	if t.Kind != "" {
		return m.limited(m.File+" threw "+t.Kind+", not an Error: "+m.clean(t.Text), place{})
	}
	text, at := m.render(t)
	if at.file == "" && strings.HasPrefix(t.Text, "SyntaxError: ") && strings.Contains(t.Frames, "(node:internal/modules/") {
		text, at = m.syntax(t)
	}
	return m.limited(text, at)
}

func (m *module) limited(text string, at place) *failure {
	if first, rest, _ := strings.Cut(text, "\n"); len(first) > maxFirstLine {
		text = cut(first, maxFirstLine) + "…\n" + rest
	}
	if len(text) > maxErrorText {
		text = cut(text, maxErrorText) + "…"
	}
	return &failure{place: at, text: text}
}

func (m *module) render(t *thrown) (string, place) {
	if t.Kind != "" {
		return m.clean(t.Text), place{}
	}
	frames, at := m.frames(t)
	first, more, _ := strings.Cut(m.clean(t.Text), "\n")
	var causes []string
	for _, c := range append([]*thrown{t.Cause}, t.Errors...) {
		if c == nil {
			continue
		}
		text, where := m.render(c)
		line, rest, _ := strings.Cut(strings.TrimPrefix(text, "Error: "), "\n")
		if at.file == "" {
			at = where
		}
		if !strings.Contains(first, line) {
			causes = append(causes, line)
		}
		if where.file != "" && (where.file != at.file || where.line != at.line) {
			frames = append(frames, "caused by "+line, rest)
		}
	}
	if len(causes) > 0 {
		first += " (cause: " + strings.Join(causes, "; ") + ")"
	}
	lines := []string{first}
	if more != "" {
		lines = append(lines, more)
	}
	return strings.Join(append(lines, frames...), "\n"), at
}

var frameLine = regexp.MustCompile(`^\s+at (async )?(?:(.*) \()?(.*?)(?::(\d+):(\d+))?\)?$`)

var defaultExport = regexp.MustCompile(`^(?:[\w$]+_default\d*|<anonymous>)$`)

func (m *module) frames(t *thrown) ([]string, place) {
	var out []string
	var at place
	for _, line := range strings.Split(t.Frames, "\n") {
		f := frameLine.FindStringSubmatch(line)
		if f == nil {
			continue
		}
		async, name, where := f[1], f[2], f[3]
		if f[4] == "" {
			out = append(out, m.clean(line))
			continue
		}
		file := m.clean(where)
		own := slices.Contains(m.Inputs, file)
		if !own && !strings.HasPrefix(file, "node_modules/") {
			continue
		}
		pos := place{file: file}
		pos.line, _ = strconv.ParseInt(f[4], 10, 64)
		pos.column, _ = strconv.ParseInt(f[5], 10, 64)
		if own && at.file == "" {
			at = pos
		}
		if name == "" || defaultExport.MatchString(name) {
			out = append(out, "    at "+async+pos.String())
		} else {
			out = append(out, "    at "+async+name+" ("+pos.String()+")")
		}
	}
	return out, at
}

func (m *module) clean(s string) string {
	var pairs []string
	add := func(path, with string) {
		pairs = append(pairs, (&url.URL{Scheme: "file", Path: path}).String(), with, "file://"+path, with, path, with)
	}
	add(m.Path, m.File)
	add(filepath.Dir(m.Path)+"/", "")
	if m.PackagesDir != "" {
		add(m.PackagesDir+"/", "")
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

func (m *module) syntax(t *thrown) (string, place) {
	lines := strings.Split(t.Head, "\n")
	text := m.clean(t.Text)
	if len(lines) < 3 {
		return "a package that " + m.File + " imports does not load: " + text, place{}
	}
	file, line, _ := strings.Cut(m.clean(lines[0]), ":")
	n, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		return text, place{}
	}
	return text, place{file: file, line: n, column: int64(strings.IndexByte(lines[2], '^') + 1)}
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
