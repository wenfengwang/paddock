// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

var version = "dev"

const usage = `Usage:
  paddock-admin models set ID --file DRAFT --from ENTRY
  paddock-admin models build --file DRAFT [--provider NAME]... [--source SNAPSHOT] --out CATALOG

Edit an offline draft or build the JSON object to embed in models.catalog.
SNAPSHOT is a local copy of models.dev/api.json, required for source bindings.
Neither command installs configuration or contacts a service.`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "paddock-admin:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "version" {
		fmt.Println("paddock-admin", version)
		return nil
	}
	if len(args) > 0 && args[len(args)-1] == "--help" {
		fmt.Println(usage)
		return nil
	}
	if len(args) < 2 || args[0] != "models" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", "", "")
	switch args[1] {
	case "set":
		from := fs.String("from", "", "")
		if len(args) < 3 || fs.Parse(args[3:]) != nil || fs.NArg() != 0 || *file == "" || *from == "" {
			return errors.New(usage)
		}
		return set(*file, args[2], *from)
	case "build":
		source, out := fs.String("source", "", ""), fs.String("out", "", "")
		providers := map[string]int{}
		fs.Func("provider", "", func(name string) error {
			if _, twice := providers[name]; twice || !config.ValidProviderName(name) {
				return errors.New("expected the name of another instance")
			}
			providers[name] = len(providers)
			return nil
		})
		if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 || *file == "" || *out == "" {
			return errors.Join(err, errors.New(usage))
		}
		if sameFile(*file, *out) || sameFile(*source, *out) {
			return errors.New("--out must differ from the inputs")
		}
		catalog, err := build(*file, *source, providers)
		if err != nil {
			return err
		}
		return atomicfile.Write(*out, bytes.NewReader(catalog), 0o600)
	}
	return errors.New(usage)
}

func sameFile(a, b string) bool {
	if a == "" {
		return false
	}
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return filepath.Clean(a) == filepath.Clean(b) || err == nil && err2 == nil && os.SameFile(x, y)
}

func set(path, id, from string) error {
	if sameFile(path, from) {
		return errors.New("--from must differ from --file")
	}
	var entry map[string]any
	var node, root yaml.Node
	if err := errors.Join(decode(from, &entry), decode(from, &node)); err != nil {
		return err
	}
	if ps := config.ValidateCatalog(map[string]any{id: entry}, nil); len(ps) != 0 {
		return ps
	}
	if _, err := readDraft(path, nil); errors.Is(err, os.ErrNotExist) {
		root.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	} else if err := errors.Join(err, decode(path, &root)); err != nil {
		return err
	}
	*child(child(root.Content[0], "local"), id) = *node.Content[0]
	data, err := yaml.Marshal(&root)
	if err != nil {
		return fmt.Errorf("encode draft: %w", err)
	}
	return atomicfile.Write(path, bytes.NewReader(data), 0o600)
}

func child(mapping *yaml.Node, name string) *yaml.Node {
	node := config.Field(mapping, name)
	if node == nil {
		node = &yaml.Node{}
		mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, node)
	}
	if node.Kind != yaml.MappingNode {
		*node = yaml.Node{Kind: yaml.MappingNode}
	}
	return node
}
