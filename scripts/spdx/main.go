// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	apache = "Apache-2.0"
	server = "AGPL-3.0-only"
	tag    = "SPDX-License-Identifier:"
)

var apacheDirs = []string{"sdk/", "agentsdk/", "harness/", "examples/", "api/proto/paddock/core/", "api/proto/paddock/options.proto"}

var skipped = []string{
	"design/",
	"internal/agentdir/primitives/",
	"internal/proto/",
	"sdk/js/packages/wire/src/gen/",
	"sdk/js/registry/src/",
}

var prefixes = map[string]string{
	".go":    "//",
	".ts":    "//",
	".tsx":   "//",
	".js":    "//",
	".mjs":   "//",
	".cjs":   "//",
	".mts":   "//",
	".proto": "//",
	".py":    "#",
	".sh":    "#",
}

func main() {
	check := flag.Bool("check", false, "report files without the right SPDX header instead of fixing them, and files that name something of a real deployment")
	flag.Parse()
	bad, err := run(".", *check, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "spdx:", err)
		os.Exit(1)
	}
	if *check && len(bad) > 0 {
		fmt.Fprintln(os.Stderr, "spdx: run `go run ./scripts/spdx` to add the headers")
	}
	internal := 0
	if *check {
		if internal, err = checkInternal(".", os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "spdx:", err)
			os.Exit(1)
		}
		if internal > 0 {
			fmt.Fprintln(os.Stderr, "spdx: the lines above name a cloud project or an id of a real deployment; use a made-up one")
		}
	}
	if *check && len(bad)+internal > 0 {
		os.Exit(1)
	}
}

func files(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root
	list, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return strings.Split(strings.TrimSpace(string(list)), "\n"), nil
}

func run(root string, check bool, out io.Writer) ([]string, error) {
	paths, err := files(root)
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, path := range paths {
		id, ok := licenseFor(path)
		if !ok {
			continue
		}
		full := filepath.Join(root, path)
		data, err := os.ReadFile(full)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		fixed := apply(data, path, id)
		if bytes.Equal(fixed, data) {
			continue
		}
		bad = append(bad, path)
		if check {
			fmt.Fprintf(out, "%s: want %s %s\n", path, tag, id)
			continue
		}
		info, err := os.Stat(full)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
		if err := os.WriteFile(full, fixed, info.Mode().Perm()); err != nil {
			return nil, fmt.Errorf("write %s: %w", path, err)
		}
		fmt.Fprintf(out, "%s: %s\n", path, id)
	}
	return bad, nil
}

func licenseFor(path string) (string, bool) {
	if _, ok := prefixes[filepath.Ext(path)]; !ok {
		return "", false
	}
	if strings.Contains("/"+path, "/testdata/") {
		return "", false
	}
	for _, s := range skipped {
		if strings.HasPrefix(path, s) {
			return "", false
		}
	}
	for _, d := range apacheDirs {
		if strings.HasPrefix(path, d) {
			return apache, true
		}
	}
	return server, true
}

func apply(data []byte, path, id string) []byte {
	line := prefixes[filepath.Ext(path)] + " " + tag + " " + id
	var head []byte
	rest := data
	if bytes.HasPrefix(rest, []byte("#!")) {
		end := bytes.IndexByte(rest, '\n') + 1
		if end == 0 {
			end = len(rest)
		}
		head, rest = rest[:end], rest[end:]
	}
	first, after, found := bytes.Cut(rest, []byte("\n"))
	if bytes.Contains(first, []byte(tag)) {
		if !found {
			after = nil
		}
		return join(head, []byte(line+"\n"), after)
	}
	if len(rest) == 0 {
		return join(head, []byte(line+"\n"), nil)
	}
	return join(head, []byte(line+"\n\n"), rest)
}

func join(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}
