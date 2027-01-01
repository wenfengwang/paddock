// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.paddockai.dev/paddock"
)

// command is declared by its usage line, written as the documentation shows it: its name, how many arguments it takes, its
// flags and what each of them may be given are read out of that line.
type command struct {
	line, note string
	reach      reach
	do         func(c *call) error
}

type reach int

const (
	offline reach = iota
	account
	remote
	inProject
)

var (
	nameInLine = regexp.MustCompile(`^[a-z][a-z-]*( [a-z][a-z-]*)*`)
	flagInLine = regexp.MustCompile(`--([a-z][a-z-]*)(?:=BOOL| ([^ )]+))?`)
	argInLine  = regexp.MustCompile(`\[?[A-Z][^ ]*`)
	words      = regexp.MustCompile(`^[a-z]\w*(\|[a-z]\w*)+$`)
	wrongValue = regexp.MustCompile(`^invalid (?:boolean )?value (".*") for (?:flag )?-([a-z-]+): `)
)

func cmd[T any](line, note string, do func(c *call) (T, error), show func(c *call, v T)) command {
	k := command{line, note, remote, func(c *call) error {
		v, err := do(c)
		return report(c, v, err, show)
	}}
	if strings.Contains(line, "--project") {
		k.reach = inProject
	}
	return k
}

type deletion struct {
	Deleted string `json:"deleted"`
}

func deletes(line, note string, do func(c *call) error) command {
	return cmd(line, note, func(c *call) (deletion, error) { return deletion{c.args[len(c.args)-1]}, do(c) },
		func(c *call, d deletion) { fmt.Fprintf(c.stdout, "deleted %s\n", d.Deleted) })
}

func (k command) name() string { return nameInLine.FindString(k.line) }

func (k command) spaced() string { return strings.ReplaceAll(k.line, "|--", " --") }

func (k command) arguments() (fewest, most int) {
	line := flagInLine.ReplaceAllString(k.spaced(), "")
	for _, arg := range argInLine.FindAllString(line, -1) {
		most++
		if arg[0] != '[' {
			fewest++
		}
		if strings.HasSuffix(arg, "...") {
			most = math.MaxInt
		}
	}
	if strings.Contains(line, " | ") {
		fewest = 0
	}
	return fewest, most
}

func (k command) flags() *flag.FlagSet {
	name, line := k.name(), k.spaced()
	if k.reach != offline {
		line += " [--local]"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, m := range flagInLine.FindAllStringSubmatch(line, -1) {
		form := m[2]
		for strings.Count(form, "]") > strings.Count(form, "[") {
			form = form[:strings.LastIndex(form, "]")]
		}
		fs.Var(&flagValue{form: form}, m[1], cmp.Or(flagHelp[name+" --"+m[1]], flagHelp[m[1]]))
	}
	return fs
}

func (k command) printUsage(w io.Writer) {
	fmt.Fprintf(w, "Usage: paddock %s\n", k.line)
	if k.note != "" {
		fmt.Fprintf(w, "\n%s\n\n", k.note)
	}
	k.flags().VisitAll(func(f *flag.Flag) {
		fmt.Fprintf(w, "  %s\n    \t%s\n", strings.TrimSpace(dashed(f.Name)+" "+f.Value.(*flagValue).form), f.Usage)
	})
}

func dashed(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

type flagValue struct {
	form   string
	values []string
}

func (g *flagValue) String() string   { return "" }
func (g *flagValue) IsBoolFlag() bool { return g.form == "" }

func (g *flagValue) Set(v string) error {
	g.values = append(g.values, v)
	n, noNumber := strconv.ParseInt(v, 10, 64)
	switch g.form {
	case "", "true|false":
		_, err := strconv.ParseBool(v)
		return wanted(err == nil, "true or false")
	case "N", "SEQ":
		return wanted(noNumber == nil, "a whole number")
	case "SEQ|head":
		return wanted(v == "" || v == "head" || noNumber == nil && n > 0, "a seq above 0, or head")
	case "SECONDS":
		return wanted(noNumber == nil, "seconds")
	case "SECONDS|none":
		return wanted(v == "none" || noNumber == nil, "seconds, or none")
	case "TIME":
		_, err := time.Parse(time.RFC3339Nano, v)
		return wanted(v == "" || err == nil, "an RFC 3339 time, such as 2026-12-01T00:00:00Z")
	case "DURATION":
		d, _ := time.ParseDuration(v)
		return wanted(d >= time.Second, "a duration of at least 1s, such as 30m")
	}
	choices := strings.Split(g.form, "|")
	return wanted(v == "" || slices.Contains(choices, v) || !words.MatchString(g.form), strings.Join(choices, " or "))
}

func wanted(ok bool, what string) error {
	if ok {
		return nil
	}
	return errors.New("want " + what)
}

type call struct {
	*app
	*client
	ctx   context.Context
	args  []string
	flags *flag.FlagSet
	in    *paddock.ProjectHandle
}

func (c *call) all(name string) []string {
	if f := c.flags.Lookup(name); f != nil {
		return f.Value.(*flagValue).values
	}
	return nil
}

func (c *call) has(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return len(c.all(name)) > 0 })
}

func (c *call) value(name string) string {
	if values := c.all(name); len(values) > 0 {
		return values[len(values)-1]
	}
	return ""
}

func (c *call) given(name string) *string {
	if !c.has(name) {
		return nil
	}
	return paddock.Ptr(c.value(name))
}

func (c *call) on(name string) bool {
	on, _ := strconv.ParseBool(c.value(name))
	return on
}

func (c *call) number(name string) int64 {
	n, _ := strconv.ParseInt(c.value(name), 10, 64)
	return n
}

func (c *call) arg(i int) string {
	if i < len(c.args) {
		return c.args[i]
	}
	return ""
}

func commaList[T ~string](s string) []T {
	out := []T{}
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, T(part))
		}
	}
	return out
}

func (c *call) parse(k command, args []string) error {
	var literal []string
	if i := slices.Index(args, "--"); i >= 0 && strings.Contains(k.line, " -- ") {
		args, literal = args[:i], args[i+1:]
	}
	for {
		err := c.flags.Parse(args)
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		if err != nil {
			text := wrongValue.ReplaceAllString(err.Error(), "--$2 $1: ")
			if name, unknown := strings.CutPrefix(text, "flag provided but not defined: -"); unknown {
				text = "unknown flag " + dashed(name)
			}
			return usageError(text)
		}
		if args = c.flags.Args(); len(args) == 0 {
			break
		}
		c.args, args = append(c.args, args[0]), args[1:]
	}
	c.args = append(c.args, literal...)
	fewest, most := k.arguments()
	if want, got := min(max(len(c.args), fewest), most), len(c.args); got != want {
		return usageError(fmt.Sprintf("want %d argument(s), got %d", want, got))
	}
	c.app.json, c.app.local, c.app.project = c.on("json"), c.on("local"), c.value("project")
	return nil
}

func (c *call) connect(r reach) (err error) {
	if r < remote {
		return nil
	}
	if c.client, err = c.app.client(); err != nil {
		return err
	}
	if project := c.using.project.value; project != "" {
		c.in = c.Project(project)
	} else if r == inProject {
		return errNoProject
	}
	return nil
}

func isHelp(arg string) bool { return arg == "-h" || arg == "--help" || arg == "-help" }

func find(args []string) (k command, rest []string, known int) {
	for _, k := range commands() {
		name, n := strings.Fields(k.name()), 0
		for n < min(len(name), len(args)) && name[n] == args[n] {
			n++
		}
		if n == len(name) {
			return k, args[n:], n
		}
		known = max(known, n)
	}
	return command{}, nil, known
}

func (a *app) run(ctx context.Context, args []string) int {
	k, rest, known := find(args)
	switch {
	case k.do != nil:
		return a.start(ctx, k, rest)
	case len(args) == 0:
		fmt.Fprint(a.stderr, help())
	case args[0] == "version" || args[0] == "--version":
		fmt.Fprintf(a.stdout, "paddock %s\n", version)
		return 0
	case known == len(args):
		fmt.Fprintf(a.stderr, "paddock: %s needs a subcommand\n\n%s", strings.Join(args, " "), help())
	case args[0] == "help" || isHelp(args[known]):
		fmt.Fprint(a.stdout, help())
		return 0
	default:
		fmt.Fprintf(a.stderr, "paddock: unknown command %q\n\n%s", strings.Join(args[:known+1], " "), help())
	}
	return 2
}

func (a *app) start(ctx context.Context, k command, args []string) int {
	c := &call{app: a, ctx: ctx, flags: k.flags()}
	err := c.parse(k, args)
	if errors.Is(err, flag.ErrHelp) {
		k.printUsage(a.stdout)
		return 0
	}
	if err == nil {
		err = c.connect(k.reach)
	}
	if err == nil {
		err = k.do(c)
	}
	var code exitCode
	var wrong usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &code):
		return int(code)
	case errors.As(err, &wrong):
		fmt.Fprintf(a.stderr, "paddock %s: %v\n\n", k.name(), wrong)
		k.printUsage(a.stderr)
		return 2
	}
	a.printError(err)
	return 1
}

func help() string {
	var b strings.Builder
	b.WriteString("paddock is the command-line tool of paddock (https://paddockai.dev).\n\nUsage:\n")
	group := ""
	for _, k := range commands() {
		if first, _, _ := strings.Cut(k.line, " "); first != group {
			group = first
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "  paddock %s\n", k.line)
		if k.note != "" {
			fmt.Fprintf(&b, "      %s\n", strings.ReplaceAll(k.note, "\n", "\n      "))
		}
	}
	return b.String() + "\n  paddock version\n\n" + generalHelp
}
