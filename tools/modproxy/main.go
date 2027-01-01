// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/mod/zip"
)

type Module struct {
	Path string
	Dir  string
}

func main() {
	version := flag.String("version", "", "the release version, vX.Y.Z")
	at := flag.String("time", "", "the release commit's time, RFC 3339")
	out := flag.String("out", "", "the proxy directory to write into")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: modproxy -version vX.Y.Z -time RFC3339 -out DIR module=dir...")
		flag.PrintDefaults()
	}
	flag.Parse()
	mods, err := parseModules(flag.Args())
	if err == nil && (*version == "" || *at == "" || *out == "") {
		err = errors.New("-version, -time, and -out are required")
	}
	if err == nil {
		err = build(mods, *version, *at, *out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "modproxy:", err)
		os.Exit(1)
	}
}

func parseModules(args []string) ([]Module, error) {
	if len(args) == 0 {
		return nil, errors.New("no modules")
	}
	var mods []Module
	for _, a := range args {
		path, dir, ok := strings.Cut(a, "=")
		if !ok || path == "" || dir == "" {
			return nil, fmt.Errorf("%q is not module=dir", a)
		}
		mods = append(mods, Module{Path: path, Dir: dir})
	}
	return mods, nil
}

func build(mods []Module, version, at, out string) error {
	if !semver.IsValid(version) || semver.Canonical(version) != version {
		return fmt.Errorf("version %q is not vX.Y.Z", version)
	}
	released := map[string]bool{}
	for _, m := range mods {
		released[m.Path] = true
	}
	for _, m := range mods {
		if err := buildOne(m, released, version, at, out); err != nil {
			return fmt.Errorf("%s: %w", m.Path, err)
		}
	}
	return nil
}

func buildOne(m Module, released map[string]bool, version, at, out string) error {
	src, err := os.ReadFile(filepath.Join(m.Dir, "go.mod"))
	if err != nil {
		return err
	}
	f, err := modfile.Parse("go.mod", src, nil)
	if err != nil {
		return err
	}
	if f.Module == nil || f.Module.Mod.Path != m.Path {
		return fmt.Errorf("%s/go.mod declares another module", m.Dir)
	}
	for _, r := range f.Require {
		if released[r.Mod.Path] {
			if err := f.AddRequire(r.Mod.Path, version); err != nil {
				return err
			}
		}
	}
	for _, r := range append([]*modfile.Replace(nil), f.Replace...) {
		if err := f.DropReplace(r.Old.Path, r.Old.Version); err != nil {
			return err
		}
	}
	f.Cleanup()
	gomod, err := f.Format()
	if err != nil {
		return err
	}

	tmp, err := os.MkdirTemp("", "modproxy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(m.Dir)); err != nil {
		return fmt.Errorf("copy %s: %w", m.Dir, err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), gomod, 0o644); err != nil {
		return err
	}

	escaped, err := module.EscapePath(m.Path)
	if err != nil {
		return err
	}
	dir := filepath.Join(out, filepath.FromSlash(escaped), "@v")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	z, err := os.Create(filepath.Join(dir, version+".zip"))
	if err != nil {
		return err
	}
	mv := module.Version{Path: m.Path, Version: version}
	if err := zip.CreateFromDir(z, mv, tmp); err != nil {
		z.Close()
		return fmt.Errorf("zip: %w", err)
	}
	if err := z.Close(); err != nil {
		return err
	}
	if _, err := zip.CheckZip(mv, z.Name()); err != nil {
		return fmt.Errorf("check zip: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, version+".mod"), gomod, 0o644); err != nil {
		return err
	}
	info, err := json.Marshal(struct{ Version, Time string }{version, at})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, version+".info"), append(info, '\n'), 0o644); err != nil {
		return err
	}
	return writeList(filepath.Join(dir, "list"), version)
}

func writeList(path, version string) error {
	seen := map[string]bool{version: true}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, v := range strings.Fields(string(b)) {
		if semver.IsValid(v) {
			seen[v] = true
		}
	}
	var list []string
	for v := range seen {
		list = append(list, v)
	}
	sort.Slice(list, func(i, j int) bool { return semver.Compare(list[i], list[j]) < 0 })
	return os.WriteFile(path, []byte(strings.Join(list, "\n")+"\n"), 0o644)
}
