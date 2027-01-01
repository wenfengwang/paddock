// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"errors"
	"maps"
	"path"
	"slices"
)

type part struct {
	Tree
	files []File
}

func (p part) Files() []File { return p.files }

// uses names the files that do something: what paddock.yaml names, the files
// of its skills and what its functions import, each with the links to it.
func (x *index) uses(d *Definition, imports map[string][]string) (map[string]bool, error) {
	paths := []string{FileName, "package.json", "package-lock.json"}
	for _, f := range d.files() {
		paths = append(append(paths, f.path), imports[f.path]...)
	}
	for _, dir := range d.SkillPaths {
		if err := x.walk(dir, func(rel, _ string) error {
			paths = append(paths, path.Join(dir, rel))
			return nil
		}); err != nil && !errors.Is(err, errManyFiles) {
			return nil, err
		}
	}
	used := map[string]bool{}
	for _, p := range paths {
		real, links, ok, err := x.trace(p)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			used[link] = true
		}
		if ok {
			used[real] = true
		}
	}
	return used, nil
}

// imports lists what each function imports, by the function's file, and why
// some cannot be bundled.
func (x *index) imports(d *Definition) (map[string][]string, []string, error) {
	imports, broken := map[string][]string{}, []string{}
	for _, name := range slices.Sorted(maps.Keys(d.Inbox)) {
		file := d.Inbox[name]
		if ok, err := x.isFile(file); err != nil {
			return nil, nil, err
		} else if !ok {
			continue
		}
		m, problems, err := Bundle(x, file)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range problems {
			broken = append(broken, "inbox "+name+": "+p)
		}
		if m != nil {
			imports[file] = m.Inputs
		}
	}
	return imports, broken, nil
}

// Release is the part of a directory that a version of a template holds, the
// files that do something. It names the other files, and what is wrong.
func Release(t Tree, d *Definition) (Tree, []string, []string, error) {
	x := indexOf(t)
	imports, broken, err := x.imports(d)
	if err != nil {
		return nil, nil, nil, err
	}
	used, err := x.uses(d, imports)
	if err != nil {
		return nil, nil, nil, err
	}
	held := part{Tree: x}
	var left []string
	for _, f := range x.files {
		if used[f.Path] {
			held.files = append(held.files, f)
		} else {
			left = append(left, f.Path)
		}
	}
	problems, err := checkTree(indexOf(held))
	if err != nil {
		return nil, nil, nil, err
	}
	if d.Name == "" && d.knows("name") {
		problems = append(problems, "paddock.yaml has no name, which a template needs. Add it, such as name: code-maintainer.")
	}
	if d.Harness == "" && d.knows("harness") {
		problems = append(problems, "paddock.yaml has no harness, which a template needs. Add harness: claude-code, or codex, pi or native.")
	}
	missing, err := checkDefinition(x, d, "the template", "Add it, or correct the path.")
	if err != nil {
		return nil, nil, nil, err
	}
	return held, left, limited(slices.Concat(problems, missing, broken)), nil
}
