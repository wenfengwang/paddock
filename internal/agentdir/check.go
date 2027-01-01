// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func Check(t Tree, d *Definition) ([]string, error) {
	x := indexOf(t)
	problems, err := checkTree(x)
	if err != nil {
		return nil, err
	}
	more, err := checkDefinition(x, d, "the commit", "Add it with git add, or correct the path.")
	if err != nil {
		return nil, err
	}
	if d.Harness == "" && len(d.Inbox) > 0 && d.knows("harness") {
		more = append(more, "paddock.yaml lists inbox entries and no harness. A session that a function starts needs one: add harness: claude-code, or codex, pi or native.")
	}
	return limited(append(problems, more...)), nil
}

func CheckTemplate(t Tree, d *Definition) ([]string, error) {
	_, left, problems, err := Release(t, d)
	if err != nil || len(problems) > 0 || len(d.unread) > 0 {
		return problems, err
	}
	for _, p := range left {
		problems = append(problems, quote(p)+" is not part of the template: paddock.yaml does not name it, and no function imports it. Leave it out.")
	}
	return limited(problems), nil
}

func checkTree(x *index) ([]string, error) {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	kept := map[string][]string{}
	var total int64
	for _, f := range x.files {
		total += f.Size
		name := quote(f.Path)
		root, out := ignored(f.Path)
		switch {
		case !usablePath(f.Path):
			add("%s cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it.", name)
		case slices.ContainsFunc(strings.Split(f.Path, "/"), dotGit):
			add("%s uses a name that git keeps for itself. Rename it.", name)
		case x.dirs[f.Path]:
			add("%s is both a file and a directory.", name)
		case out:
			kept[root] = append(kept[root], f.Path)
		case f.Mode == ModeSubmodule:
			add("%s is a git submodule, which is not supported. Take it out with git rm --cached %s, and commit its files instead.", name, name)
		case f.Mode == ModeLink:
			l, err := x.link(f.Path)
			switch {
			case err != nil:
				return nil, err
			case strings.HasPrefix(l.to, "/"):
				add("%s is a symbolic link to %s. Make the target relative, or put the file itself there.", name, quote(l.to))
			case l.outside:
				add("%s is a symbolic link to %s, which is outside this directory. Put the file itself there instead.", name, quote(l.to))
			case l.through != "":
				add("%s is a symbolic link that goes through another one, %s. Point it at the file itself.", name, quote(l.through))
			}
		}
	}
	for _, root := range slices.Sorted(maps.Keys(kept)) {
		what := quote(kept[root][0])
		if n := len(kept[root]); n > 1 {
			what += fmt.Sprintf(" and %s more in %s", count(n-1), quote(root))
		}
		why := "git ignores it, because it is not part of your definition"
		if strings.EqualFold(path.Base(root), "node_modules") {
			why = "packages are installed from package.json and package-lock.json"
		}
		add("%s cannot be in a commit: %s. Take it out with git rm -r --cached %s.", what, why, quote(root))
	}
	if n := len(x.files); n > MaxFiles {
		add("This directory has %s files, more than the %s it may have. Most are in %s. Take out what is not needed.", count(n), count(MaxFiles), quote(x.fullest()))
	}
	if total > MaxBytes {
		big := slices.MaxFunc(x.files, func(a, b File) int { return int(a.Size - b.Size) })
		add("This directory has %s of files, more than the %s it may have. The largest is %s, %s. Take out what is not needed.", size(total), size(MaxBytes), quote(big.Path), size(big.Size))
	}
	return problems, nil
}

func (x *index) fullest() string {
	in := map[string]int{}
	most := "."
	for _, f := range x.files {
		top, _, nested := strings.Cut(f.Path, "/")
		if !nested {
			top = "."
		}
		if in[top]++; in[top] > in[most] {
			most = top
		}
	}
	return most
}

type named struct{ field, path string }

func (d *Definition) files() []named {
	out := []named{{"instructions", d.Instructions}, {"environment.setup", d.Setup}}
	for _, name := range slices.Sorted(maps.Keys(d.Inbox)) {
		out = append(out, named{"inbox." + name, d.Inbox[name]})
	}
	return slices.DeleteFunc(out, func(n named) bool { return n.path == "" })
}

func checkDefinition(x *index, d *Definition, in, fix string) ([]string, error) {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if n := len(d.Inbox); n > MaxEntries {
		add("paddock.yaml lists %d inbox entries, more than the %d an agent may have. Take some out.", n, MaxEntries)
	}
	for _, f := range d.files() {
		real, ok, err := x.resolve(f.path)
		if err != nil {
			return nil, err
		}
		if _, file := x.at[real]; ok && file {
			continue
		}
		if ok {
			add("paddock.yaml names %s as %s, and that is a directory. Name a file.", quote(f.path), f.field)
			continue
		}
		what, err := x.missing(f.path, in, fix)
		if err != nil {
			return nil, err
		}
		add("paddock.yaml names %s as %s, and %s", quote(f.path), f.field, what)
	}
	for _, s := range d.Config.GetSkills() {
		dir := d.SkillPaths[s.GetName()]
		if dir == "" {
			continue
		}
		if ok, err := x.isFile(dir); err != nil {
			return nil, err
		} else if ok {
			add("The path of the skill %s is the file %s. Name the directory that holds its SKILL.md, such as skills/%s.", s.GetName(), quote(dir), s.GetName())
			continue
		}
		file := path.Join(dir, "SKILL.md")
		b, ok, err := x.open(file)
		if err != nil {
			return nil, err
		}
		if !ok {
			what, err := x.missing(file, in, fix)
			if err != nil {
				return nil, err
			}
			add("The skill %s needs the file %s, and %s", s.GetName(), quote(file), what)
			continue
		}
		if own := skillName(b); own != "" && own != s.GetName() {
			add("%s calls the skill %s, and paddock.yaml lists it as %s. Give it one name in both.", quote(file), quote(own), s.GetName())
		}
		var total int64
		err = x.walk(dir, func(_, real string) error {
			total += x.at[real].Size
			return nil
		})
		if errors.Is(err, errManyFiles) {
			add("The skill %s has more than %s files behind the symbolic links in it. Take out the links that lead back up.", s.GetName(), count(MaxFiles))
			continue
		}
		if err != nil {
			return nil, err
		}
		if total > maxSkill {
			add("The skill %s has %s of files, more than the %s a skill may have. Move large files out of %s.", s.GetName(), size(total), size(maxSkill), quote(dir))
		}
	}
	return problems, nil
}

func (x *index) missing(p, in, fix string) (string, error) {
	if x.at[p].Mode != ModeLink {
		return in + " does not have that file. " + fix + x.suggest(p), nil
	}
	l, err := x.link(p)
	return fmt.Sprintf("that is a symbolic link to %s, which %s does not have. Put the file itself there, or correct the link.", quote(l.to), in), err
}

func (x *index) suggest(p string) string {
	base := path.Base(p)
	var same []string
	for _, f := range x.files {
		if strings.EqualFold(f.Path, p) {
			return " Did you mean " + quote(f.Path) + "?"
		}
		if strings.EqualFold(path.Base(f.Path), base) && base != "SKILL.md" {
			same = append(same, f.Path)
		}
	}
	if len(same) == 1 {
		return " Did you mean " + quote(same[0]) + "?"
	}
	return ""
}

func skillName(b []byte) string {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	head, ok := bytes.CutPrefix(b, []byte("---\n"))
	if !ok {
		return ""
	}
	head, _, ok = bytes.Cut(head, []byte("\n---"))
	var front struct {
		Name yaml.Node `yaml:"name"`
	}
	if !ok || yaml.Unmarshal(head, &front) != nil || front.Name.Kind != yaml.ScalarNode || isNull(&front.Name) {
		return ""
	}
	return front.Name.Value
}

// listing says which field a file of this name is listed in, and how, if it
// does something only then.
func listing(p string) (field, how string) {
	dir, file := path.Split(p)
	switch dir = strings.TrimSuffix(dir, "/"); {
	case p == "AGENTS.md":
		return "instructions", "Set instructions to AGENTS.md"
	case strings.HasPrefix(p, "inbox/") && isModule(p, modules):
		return "inbox", "List it under inbox"
	case file == "SKILL.md" && path.Dir(dir) == "skills":
		return "config", fmt.Sprintf("List it under config.skills as {name: %s, path: %s}", quote(path.Base(dir)), quote(dir))
	}
	return "", ""
}

// Unlisted has a line for each added file that would have to be listed to do
// something. What the functions import comes by their files, or is nil when
// nobody asked yet.
func Unlisted(t Tree, d *Definition, added []string, imports map[string][]string) ([]string, error) {
	x := indexOf(t)
	used, err := x.uses(d, imports)
	idle := func(p string) bool {
		field, _ := listing(p)
		return field != "" && d.knows(field) && !used[p]
	}
	if err == nil && imports == nil && slices.ContainsFunc(added, idle) {
		if imports, _, err = x.imports(d); err == nil {
			used, err = x.uses(d, imports)
		}
	}
	if err != nil {
		return nil, err
	}
	unknown := slices.ContainsFunc(slices.Collect(maps.Values(d.Inbox)), func(file string) bool { return imports[file] == nil })
	var problems []string
	for _, p := range slices.Sorted(slices.Values(added)) {
		if field, how := listing(p); idle(p) && !(field == "inbox" && unknown) {
			problems = append(problems, quote(p)+" is new and not listed in paddock.yaml, so it would do nothing. "+how+", or delete it.")
		}
	}
	return limited(problems), nil
}
