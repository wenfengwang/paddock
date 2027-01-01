// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// Role names what a binary runs, and so which keys of the file it requires
// (675 §4.1). A binary passes every role it runs; RoleServer stands for all of
// them in paddock server's form of the file. RoleDefaultAuthPlugin is
// the api with the default auth plugin, which requires keys.deployment_secret.
// With no role, a file of either form is read for what it says.
type Role uint8

const (
	RoleAPI Role = 1 << iota
	RoleDefaultAuthPlugin
	RoleGateway
	RoleRuntime
	RoleModels
	RoleServer
)

const (
	FileName      = "paddock-server.yaml"
	HostedPath    = "/etc/paddock/" + FileName
	maxFileBytes  = 1 << 20
	allServerRole = RoleAPI | RoleDefaultAuthPlugin | RoleGateway | RoleRuntime | RoleModels | RoleServer
)

type Problem struct {
	Path    string
	Message string
}

func (p Problem) String() string { return strings.TrimPrefix(p.Path+": "+p.Message, ": ") }

type Problems []Problem

func (ps Problems) Error() string {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = p.String()
	}
	return strings.Join(lines, "\n")
}

func (ps *Problems) add(path, format string, args ...any) {
	*ps = append(*ps, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
}

type Error struct {
	File     string
	Problems Problems
}

func (e *Error) Error() string { return e.File + ":\n" + e.Problems.Error() }

// Load reads the file at path, checks it for a binary that runs roles and
// returns it, or an *Error with every problem found.
func Load(path string, roles Role) (*File, error) {
	var ps Problems
	info, err := os.Stat(path)
	if err == nil && info.Mode().Perm()&0o007 != 0 {
		ps.add("", "the file's mode %04o grants access to others; it holds secrets, so make it 0600, or 0440 for a group", info.Mode().Perm())
	}
	var data []byte
	if err == nil && info.Size() <= maxFileBytes {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		ps.add("", "cannot read the file: %v", errors.Unwrap(err))
		return nil, &Error{File: path, Problems: ps}
	}
	if info.Size() > maxFileBytes {
		ps.add("", "the file is larger than %d bytes", maxFileBytes)
		return nil, &Error{File: path, Problems: ps}
	}
	f, more := Parse(data, roles)
	if ps = append(ps, more...); len(ps) > 0 {
		return nil, &Error{File: path, Problems: ps}
	}
	return f, nil
}

// Parse checks the file's contents for a binary that runs roles: against
// the schema, then the keys the roles require and the rules the schema
// cannot state. It returns the file with its defaults, or every problem.
func Parse(data []byte, roles Role) (*File, Problems) {
	if len(data) > maxFileBytes {
		return nil, Problems{{Message: fmt.Sprintf("the file is larger than %d bytes", maxFileBytes)}}
	}
	if roles&RoleServer != 0 {
		roles = allServerRole
	}
	value, root, ps := decodeYAML(data)
	if len(ps) > 0 {
		return nil, ps
	}
	validate(value, &ps)
	check(value, roles, &ps)
	if len(ps) > 0 {
		return nil, ps.sorted()
	}
	fill(fileSchema(), value)
	dropUnused(value, roles)
	orderCatalog(value, root)
	var f File
	b, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		return nil, Problems{{Message: "decode the file: " + err.Error()}}
	}
	for _, u := range []*string{&f.Deployment.PublicURL, &f.Models.PublicURL} {
		*u = strings.TrimRight(*u, "/")
	}
	for i := range f.Models.Providers {
		f.Models.Providers[i].BaseURL = strings.TrimRight(f.Models.Providers[i].BaseURL, "/")
	}
	return &f, nil
}

func (ps Problems) sorted() Problems {
	slices.SortFunc(ps, func(a, b Problem) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Message, b.Message))
	})
	return slices.Compact(ps)
}
