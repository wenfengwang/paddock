// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

var initCommands = []command{
	{"init [DIR] [--name NAME] [--harness claude-code|codex|pi|native] [--description TEXT] [--minimal] [--json]",
		"init writes paddock.yaml, AGENTS.md and, without --minimal, a function that a webhook runs and one that\n" +
			"runs every week, both listed in paddock.yaml. It never overwrites a file.", offline, initTemplate},
}

const initAgents = `# Instructions

You are an agent with your own computer. Work in your workspace, keep answers short,
and say what you did and what you found.
`

type initFile struct{ path, content string }

func initTemplate(c *call) error {
	dir := cmp.Or(c.arg(0), ".")
	doc := filepath.Join(dir, agentdir.FileName)
	if _, err := os.Lstat(doc); err == nil {
		return fmt.Errorf("%s already exists; init writes a new template and overwrites nothing", doc)
	}
	files, err := initFiles(c, dir)
	if err != nil {
		return err
	}
	written, kept := []string{}, []string{}
	for _, f := range files {
		name := filepath.Join(dir, f.path)
		if err := writeNew(name, f.content); errors.Is(err, fs.ErrExist) {
			kept = append(kept, f.path)
		} else if err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		} else {
			written = append(written, f.path)
		}
	}
	if c.json {
		return c.printJSON(map[string]any{"written": written, "kept": kept})
	}
	for _, p := range written {
		fmt.Fprintf(c.stdout, "wrote %s\n", p)
	}
	for _, p := range kept {
		fmt.Fprintf(c.stdout, "kept %s (it exists; init overwrites nothing)\n", p)
	}
	fmt.Fprintf(c.stdout, "\nNext:\n  paddock server start\n  paddock templates create --local %s\n", dir)
	return nil
}

var readmeFunction = regexp.MustCompile("(?s)```ts\n// (inbox/([a-z0-9-]+)\\.ts)\n(.*?)```\n")

func initFiles(c *call, dir string) ([]initFile, error) {
	description := cmp.Or(c.value("description"), "An agent that answers in its own workspace")
	if strings.TrimSpace(description) == "" || strings.ContainsAny(description, "\r\n") {
		return nil, errors.New("--description must be one non-blank line")
	}
	doc := "# Only what this file lists is on.\n# Reference: https://docs.paddockai.dev/guides/agent-directory#paddock-yaml\n"
	for _, f := range [][2]string{{"name", cmp.Or(c.value("name"), defaultName(dir))}, {"description", description},
		{"harness", cmp.Or(c.value("harness"), "claude-code")}, {"instructions", "AGENTS.md"}} {
		value, _ := yaml.Marshal(f[1])
		doc += f[0] + ": " + string(value)
	}
	var functions []initFile
	if !c.on("minimal") {
		doc += "inbox:\n"
		for _, m := range readmeFunction.FindAllStringSubmatch(agentdir.Readme, -1) {
			doc += "  " + m[2] + ": " + m[1] + "\n"
			functions = append(functions, initFile{m[1], m[3]})
		}
	}
	_, problems, err := agentdir.Read(agentdir.Map(map[string][]byte{agentdir.FileName: []byte(doc)}))
	if err != nil {
		return nil, err
	}
	for i, p := range problems {
		_, problems[i], _ = strings.Cut(p, ": ")
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return append([]initFile{{agentdir.FileName, doc}, {"AGENTS.md", initAgents}}, functions...), nil
}

func writeNew(name, content string) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}

var notInName = regexp.MustCompile(`[^a-z0-9-]+`)

func defaultName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	name := strings.Trim(notInName.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-")
	return cmp.Or(strings.Trim(name[:min(len(name), 64)], "-"), "agent")
}
