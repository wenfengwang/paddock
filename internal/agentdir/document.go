// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// aLine is what the library counts as one, with its end.
var aLine = regexp.MustCompile("[^\n\r\u0085\u2028\u2029]*(\r\n|[\n\r\u0085\u2028\u2029])")

// document is paddock.yaml while it changes: was is what its lines say, and
// root what they shall say. A file in UTF-16 has no lines, and is written anew.
type document struct {
	lines     []string
	was, root *yaml.Node
}

func openDocument(x *index) (*document, error) {
	raw, err := x.Read(FileName)
	if err != nil {
		return nil, fmt.Errorf("agentdir: read paddock.yaml: %w", err)
	}
	was, problem := parse(raw)
	if problem != "" {
		return nil, errors.New("agentdir: " + problem)
	}
	root, _ := parse(raw)
	d := &document{was: was, root: root}
	if text := strings.TrimSuffix(string(raw), "\n"); text != "" && utf8.ValidString(text) {
		d.lines = aLine.FindAllString(text+"\n", -1)
	}
	return d, nil
}

func (d *document) text() ([]byte, error) {
	for _, lines := range [][]string{d.render(d.was, d.root, 0, len(d.lines)), encode(d.root, 0)} {
		if say(lines, d.root) {
			return []byte(cmp.Or(strings.Join(lines, ""), "\n")), nil
		}
	}
	return nil, errors.New("agentdir: paddock.yaml cannot be written")
}

func say(lines []string, n *yaml.Node) bool {
	is, problem := parse([]byte(strings.Join(lines, "")))
	return problem == "" && same(is, n, false)
}

// same also takes a reference to a secret and its placeholder as one, if texts
// may refer.
func same(a, b *yaml.Node, refer bool) bool {
	x, y := a.Value, b.Value
	if refer {
		x, y = placeholders(x), placeholders(y)
	}
	return a.Kind == b.Kind && a.ShortTag() == b.ShortTag() && (a.Kind != yaml.ScalarNode || x == y) &&
		slices.EqualFunc(a.Content, b.Content, func(a, b *yaml.Node) bool { return same(a, b, refer) })
}

func inBlocks(n *yaml.Node) bool {
	return len(n.Content) > 0 && n.Style&yaml.FlowStyle == 0
}

func step(n *yaml.Node) int {
	if n.Kind == yaml.MappingNode {
		return 2
	}
	return 1
}

// place is where a child is: its comment from lead, itself from start, and
// what is between it and the next one from end.
type place struct{ lead, start, end, next int }

func (d *document) places(n *yaml.Node, from, to int) []place {
	out := make([]place, len(n.Content)/step(n))
	for i := len(out) - 1; i >= 0; i-- {
		p := place{start: n.Content[i*step(n)].Line - 1, end: to, next: to}
		for n.Kind == yaml.SequenceNode && p.start > from && !strings.HasPrefix(strings.TrimLeft(d.lines[p.start], " "), "-") {
			p.start--
		}
		in := indent(d.lines[p.start])
		for p.end > p.start+1 && (blank(d.lines[p.end-1]) || comment(d.lines[p.end-1], in)) {
			p.end--
		}
		for p.lead = p.start; p.lead > from && comment(d.lines[p.lead-1], in); {
			p.lead--
		}
		out[i], to = p, p.lead
	}
	return out
}

func blank(line string) bool { return strings.TrimSpace(line) == "" }

func indent(line string) int { return len(line) - len(strings.TrimLeft(line, " \t")) }

// comment says whether a line has a comment that is not about what is deeper
// than in.
func comment(line string, in int) bool {
	return strings.HasPrefix(line, "...") || indent(line) <= in && strings.HasPrefix(line[indent(line):], "#")
}

// render says n in the lines from..to, where was is. What did not change keeps
// its lines, and so do the comments and empty lines between.
func (d *document) render(was, n *yaml.Node, from, to int) []string {
	if !inBlocks(was) || to == 0 {
		return append(slices.Clone(d.lines[from:to]), encode(n, 0)...)
	}
	places, next := d.places(was, from, to), 0
	if places[0].lead == 0 {
		places[0].lead = places[0].start
	}
	out := slices.Clone(d.lines[from:places[0].lead])
	added := func() {
		for ; next < len(n.Content) && n.Content[next].Line == 0; next += step(n) {
			out = append(out, encodeChild(n, next, indent(d.lines[places[0].start]))...)
		}
	}
	added()
	for i, p := range places {
		if next < len(n.Content) && n.Content[next].Line == was.Content[i*step(n)].Line {
			out = append(out, d.lines[p.lead:p.start]...)
			out = append(out, d.child(was, n, i*step(n), next, p)...)
			next += step(n)
		} else {
			for p.end < p.next && blank(d.lines[p.end]) && (len(out) == 0 || blank(out[len(out)-1])) {
				p.end++
			}
		}
		added()
		out = append(out, d.lines[p.end:p.next]...)
	}
	return out
}

func (d *document) child(was, n *yaml.Node, i, j int, p place) []string {
	old, v := was.Content[i+step(n)-1], n.Content[j+step(n)-1]
	switch {
	case same(old, v, false):
		return d.lines[p.start:p.end]
	case v.Line == 0 || !inBlocks(old):
		return encodeChild(n, j, indent(d.lines[p.start]))
	case n.Kind == yaml.MappingNode:
		return append(slices.Clone(d.lines[p.start:p.start+1]), d.render(old, v, p.start+1, p.end)...)
	}
	line := d.lines[p.start]
	before, after, _ := strings.Cut(line, "-")
	d.lines[p.start] = before + " " + after
	out := d.render(old, v, p.start, p.end)
	d.lines[p.start] = line
	out[0] = before + "-" + out[0][len(before)+1:]
	return out
}

func encodeChild(n *yaml.Node, i, in int) []string {
	wrap := &yaml.Node{Kind: n.Kind}
	for _, c := range n.Content[i : i+step(n)] {
		bare := *c
		bare.HeadComment, bare.FootComment = "", ""
		wrap.Content = append(wrap.Content, &bare)
	}
	return encode(wrap, in)
}

func encode(n *yaml.Node, in int) []string {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if len(n.Content) == 0 || enc.Encode(n) != nil {
		return nil
	}
	enc.Close()
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			l = strings.Repeat(" ", in) + l
		}
		lines[i] = l + "\n"
	}
	return lines
}

func keys(m *yaml.Node) []string {
	var out []string
	for i := 0; i+1 < len(m.Content); i += 2 {
		out = append(out, m.Content[i].Value)
	}
	return out
}

func value(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key && !isNull(m.Content[i+1]) {
			return m.Content[i+1]
		}
	}
	return nil
}

func set(m *yaml.Node, key string, v *yaml.Node, order []string) {
	names := keys(m)
	if i := slices.Index(names, key); i >= 0 {
		k, old := m.Content[2*i], m.Content[2*i+1]
		comment := strings.TrimSpace(k.LineComment + " " + old.LineComment)
		if k.LineComment = comment; len(v.Content) == 0 {
			k.LineComment, v.LineComment = "", comment
		}
		m.Content[2*i+1] = v
		return
	}
	at := len(names)
	if place := slices.Index(order, key); place >= 0 {
		at = 0
		for i, name := range names {
			if slices.Index(order, name) < place {
				at = i + 1
			}
		}
	}
	m.Content = slices.Insert(m.Content, 2*at, str(key), v)
}

func drop(m *yaml.Node, key string) {
	if i := slices.Index(keys(m), key); i >= 0 {
		m.Content = slices.Delete(m.Content, 2*i, 2*i+2)
	}
}

// str is a text as the library likes to write it, or in double quotes if that
// is read as something else in the lines of a document.
func str(v string) *yaml.Node {
	n := &yaml.Node{}
	n.SetString(v)
	list := &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{n}}
	if !say(encode(list, 2), list) {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}
