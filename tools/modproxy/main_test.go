// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "lib", "go.mod"), "module example.com/lib\n\ngo 1.22\n")
	write(t, filepath.Join(root, "lib", "lib.go"), "package lib\n\nfunc Name() string { return \"lib\" }\n")
	write(t, filepath.Join(root, "client", "go.mod"), "module example.com/client\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n")
	write(t, filepath.Join(root, "client", "client.go"), "package client\n\nimport \"example.com/lib\"\n\nfunc Name() string { return \"client of \" + lib.Name() }\n")
	write(t, filepath.Join(root, "client", "nested", "go.mod"), "module example.com/client/nested\n\ngo 1.22\n")
	write(t, filepath.Join(root, "client", "nested", "n.go"), "package nested\n")
	return root
}

func TestBuild(t *testing.T) {
	root := repo(t)
	out := t.TempDir()
	write(t, filepath.Join(out, "example.com", "lib", "@v", "list"), "v0.0.1\nv0.0.10\n")
	mods := []Module{{Path: "example.com/lib", Dir: filepath.Join(root, "lib")}, {Path: "example.com/client", Dir: filepath.Join(root, "client")}}
	if err := build(mods, "v0.0.2", "2026-11-23T05:00:00Z", out); err != nil {
		t.Fatal(err)
	}

	gomod, err := os.ReadFile(filepath.Join(out, "example.com", "client", "@v", "v0.0.2.mod"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := modfile.Parse("go.mod", gomod, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Replace) != 0 || len(f.Require) != 1 || f.Require[0].Mod != (module.Version{Path: "example.com/lib", Version: "v0.0.2"}) {
		t.Fatalf("client go.mod:\n%s", gomod)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "client", "go.mod")); !strings.Contains(string(b), "replace") {
		t.Fatal("the checkout's go.mod was changed")
	}

	for _, m := range mods {
		dir := filepath.Join(out, m.Path, "@v")
		z := filepath.Join(dir, "v0.0.2.zip")
		if _, err := zip.CheckZip(module.Version{Path: m.Path, Version: "v0.0.2"}, z); err != nil {
			t.Errorf("%s: %v", z, err)
		}
		var info struct{ Version, Time string }
		b, err := os.ReadFile(filepath.Join(dir, "v0.0.2.info"))
		if err != nil || json.Unmarshal(b, &info) != nil || info.Version != "v0.0.2" || info.Time != "2026-11-23T05:00:00Z" {
			t.Errorf("%s info %s, %v", m.Path, b, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(out, "example.com", "lib", "@v", "list")); string(b) != "v0.0.1\nv0.0.2\nv0.0.10\n" {
		t.Errorf("lib list %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "example.com", "client", "@v", "list")); string(b) != "v0.0.2\n" {
		t.Errorf("client list %q", b)
	}
	if err := build(mods, "0.0.2", "2026-11-23T05:00:00Z", t.TempDir()); err == nil {
		t.Error("a version without v was accepted")
	}

	if testing.Short() {
		return
	}
	app := t.TempDir()
	write(t, filepath.Join(app, "go.mod"), "module example.com/app\n\ngo 1.22\n")
	write(t, filepath.Join(app, "main.go"), "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/client\"\n)\n\nfunc main() { fmt.Println(client.Name()) }\n")
	env := append(os.Environ(), "GOPROXY=file://"+filepath.ToSlash(out), "GOSUMDB=off", "GOFLAGS=-mod=mod -modcacherw",
		"GOMODCACHE="+t.TempDir(), "GOTOOLCHAIN=local", "GOWORK=off")
	for _, args := range [][]string{{"get", "example.com/client@v0.0.2"}, {"run", "."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir, cmd.Env = app, env
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, b)
		}
		if args[0] == "run" && string(b) != "client of lib\n" {
			t.Fatalf("go run printed %q", b)
		}
	}
}

func TestParseModules(t *testing.T) {
	mods, err := parseModules([]string{"go.paddockai.dev/agentsdk=agentsdk", "go.paddockai.dev/paddock=sdk/go/paddock"})
	if err != nil || len(mods) != 2 || mods[1] != (Module{Path: "go.paddockai.dev/paddock", Dir: "sdk/go/paddock"}) {
		t.Fatalf("%v %v", mods, err)
	}
	for _, bad := range []string{"agentsdk", "=dir", "x="} {
		if _, err := parseModules([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
