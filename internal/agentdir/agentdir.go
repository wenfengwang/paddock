// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"errors"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	ModeFile       = 0o100644
	ModeExecutable = 0o100755
	ModeLink       = 0o120000
	ModeSubmodule  = 0o160000
)

type File struct {
	Path string
	Mode uint32
	Size int64
	// ID is git's name for the content, in a tree of a repository.
	ID string
}

type Tree interface {
	Files() []File
	Read(path string) ([]byte, error)
}

type Definition struct {
	*linkv1.Definition
	root *yaml.Node
	// unread has the path of each value with a problem in it, "" for the file.
	unread map[string]bool
}

func (d *Definition) knows(field string) bool { return !d.unread[""] && !d.unread[field] }

type memory struct {
	files   []File
	content map[string][]byte
}

func Map(files map[string][]byte) Tree {
	m := memory{content: files}
	for p, b := range files {
		m.files = append(m.files, File{Path: p, Mode: ModeFile, Size: int64(len(b))})
	}
	sortFiles(m.files)
	return m
}

func (m memory) Files() []File { return m.files }

func (m memory) Read(path string) ([]byte, error) {
	b, ok := m.content[path]
	if !ok {
		return nil, errors.New("agentdir: no file " + path)
	}
	return b, nil
}

func sortFiles(files []File) {
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
}
