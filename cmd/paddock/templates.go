// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"go.paddockai.dev/paddock"
)

var templateCommands = []command{
	cmd("templates create DIR [--message TEXT] [--project PROJECT] [--json]",
		"It publishes paddock.yaml, the files it names, what its functions import, and package.json with its lock file,\n"+
			"as the template's next version, and prints which files of DIR it left out. When they are the files of the latest\n"+
			"version, nothing is created.", publishTemplate, showPublished),
	cmd("templates list [--project PROJECT] [--json]", "",
		func(c *call) ([]paddock.Template, error) {
			return collect(c.in.Templates.List(c.ctx, paddock.ListOptions{}))
		},
		list("No templates.", "TEMPLATE\tHARNESS\tMODEL\tCREATED", func(c *call, t paddock.Template) []string {
			return []string{fmt.Sprintf("%s@%d", t.Name, t.Version), t.Harness, orDash(t.Model), c.time(t.CreatedAt)}
		})),
	cmd("templates get NAME[@VERSION] [--project PROJECT] [--json]", "", getTemplate, showTemplate),
	deletes("templates delete NAME[@VERSION] [--project PROJECT] [--json]",
		"NAME deletes the template and every version of it; NAME@VERSION deletes that version only.\n"+
			"The agents made from it keep their copy of its files.",
		func(c *call) error {
			name, version, err := templateVersion(c.args[0])
			switch {
			case err != nil:
				return err
			case version == 0:
				return c.in.Templates.Delete(c.ctx, name)
			}
			return c.in.Templates.DeleteVersion(c.ctx, name, version)
		}),
}

func templateVersion(ref string) (name string, version int64, err error) {
	name, n, versioned := strings.Cut(ref, "@")
	if !versioned {
		return name, 0, nil
	}
	if version, err = strconv.ParseInt(n, 10, 64); err != nil || name == "" || version < 1 {
		return "", 0, usageError(fmt.Sprintf("%q: want NAME or NAME@VERSION", ref))
	}
	return name, version, nil
}

type published struct {
	*paddock.CreateVersionResponse
	files int
}

func publishTemplate(c *call) (published, error) {
	dir := c.args[0]
	if _, err := os.Lstat(filepath.Join(dir, agentdir.FileName)); errors.Is(err, fs.ErrNotExist) {
		return published{}, fmt.Errorf("%s has no paddock.yaml; paddock init %s writes one", dir, dir)
	}
	t, err := c.packTemplate(dir, dir)
	if err != nil {
		return published{}, err
	}
	v, err := c.in.Templates.CreateVersion(c.ctx, t.name, paddock.CreateVersionRequest{Bundle: t.bundle, Message: c.value("message")})
	return published{v, t.files}, err
}

func showPublished(c *call, p published) {
	ref := fmt.Sprintf("%s@%d", p.Version.Name, p.Version.Version)
	switch {
	case p.Created:
		fmt.Fprintf(c.stdout, "created %s (%d %s)\n", ref, p.files, plural(p.files, "file", "files"))
	case c.value("message") != "":
		fmt.Fprintf(c.stdout, "unchanged: %s has the same files, and keeps the message it has\n", ref)
	default:
		fmt.Fprintf(c.stdout, "unchanged: %s has the same files\n", ref)
	}
}

type packedTemplate struct {
	name   string
	bundle []byte
	files  int
}

func (a *app) packTemplate(dir, source string) (*packedTemplate, error) {
	tree, err := agentdir.Dir(dir)
	if err != nil {
		return nil, err
	}
	d, problems, err := agentdir.Read(tree)
	if err != nil {
		return nil, err
	}
	held, left, more, err := agentdir.Release(tree, d)
	if err != nil {
		return nil, err
	}
	if problems = append(problems, more...); len(problems) > 0 {
		return nil, fmt.Errorf("%s is not a valid template:\n  %s", source, strings.Join(problems, "\n  "))
	}
	bundle, err := agentdir.Pack(held)
	if err != nil {
		return nil, err
	}
	if lines := leftOut(held, left); len(lines) > 0 {
		fmt.Fprintf(a.stderr, "Left out, because paddock.yaml does not name them and no function imports them:\n  %s\n", strings.Join(lines, "\n  "))
	}
	return &packedTemplate{d.Name, bundle, len(held.Files())}, nil
}

const maxLeftOut = 20

func leftOut(held agentdir.Tree, left []string) []string {
	used := map[string]bool{}
	for _, f := range held.Files() {
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			used[d] = true
		}
	}
	files := map[string]int{}
	var lines []string
	for _, p := range left {
		what := p
		for i, c := range p {
			if c == '/' && !used[p[:i]] {
				what = p[:i+1]
				break
			}
		}
		if files[what]++; files[what] == 1 {
			lines = append(lines, what)
		}
	}
	for i, l := range lines {
		if strings.HasSuffix(l, "/") {
			lines[i] = fmt.Sprintf("%s (%d %s)", l, files[l], plural(files[l], "file", "files"))
		}
	}
	if n := len(lines); n > maxLeftOut {
		lines = append(lines[:maxLeftOut], fmt.Sprintf("and %d more", n-maxLeftOut))
	}
	return lines
}

type readTemplate struct {
	Version *paddock.TemplateVersion `json:"version"`
	Files   []paddock.DefinitionFile `json:"files"`
}

func getTemplate(c *call) (t readTemplate, err error) {
	name, version, err := templateVersion(c.args[0])
	if err != nil {
		return t, err
	}
	if version == 0 {
		latest, err := c.in.Templates.Get(c.ctx, name)
		if err != nil {
			return t, err
		}
		version = latest.Version
	}
	if t.Version, err = c.in.Templates.GetVersion(c.ctx, name, version); err != nil {
		return t, err
	}
	t.Files, err = collect(c.in.Templates.ListFiles(c.ctx, name, version, paddock.ListOptions{}))
	return t, err
}

func showTemplate(c *call, t readTemplate) {
	v := t.Version
	c.fields([][2]string{{"template", fmt.Sprintf("%s@%d", v.Name, v.Version)}, {"harness", v.Harness}, {"model", orDash(v.Model)},
		{"digest", v.Digest}, {"created", c.time(v.CreatedAt)}, {"message", strings.ReplaceAll(orDash(v.Message), "\n", "\n\t")}})
	if len(v.Secrets) > 0 {
		fmt.Fprintln(c.stdout, "secrets:")
	}
	for _, s := range v.Secrets {
		fmt.Fprintf(c.stdout, "  %s: %s\n", s.Name, orDash(s.Description))
	}
	fmt.Fprintln(c.stdout, "files:")
	for _, f := range t.Files {
		fmt.Fprintf(c.stdout, "  %s (%d bytes)\n", f.Path, f.Size)
	}
}
