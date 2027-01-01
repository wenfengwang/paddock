// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const File = "etc/paddock/secrets.json"

func Path(root string) string {
	if root == "" {
		root = "/"
	}
	return filepath.Join(root, File)
}

type Secrets struct {
	Credentials []Credential `json:"credentials"`
	Secrets     []Secret     `json:"secrets"`
}

type Credential struct {
	Audience string `json:"audience"`
	Host     string `json:"host"`
	Injected bool   `json:"injected"`
}

type Secret struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Hosts []Host `json:"hosts"`
}

type Host struct {
	Host     string `json:"host"`
	Header   string `json:"header"`
	Auth     string `json:"auth"`
	Username string `json:"username,omitempty"`
	Injected bool   `json:"injected"`
}

func Read(path string) (Secrets, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Secrets{}, nil
	}
	if err != nil {
		return Secrets{}, fmt.Errorf("read %s: %w", path, err)
	}
	var s Secrets
	if err := json.Unmarshal(b, &s); err != nil {
		return Secrets{}, fmt.Errorf("decode %s: %w", path, err)
	}
	return s, nil
}

func (s Secrets) Vars() map[string]string {
	vars := map[string]string{}
	for _, sec := range s.Secrets {
		vars[sec.Name] = sec.Value
	}
	return vars
}

func (s Secrets) Env(helper string) map[string]string {
	env := s.Vars()
	if helper == "" {
		return env
	}
	n := 0
	set := func(key, value string) {
		env[fmt.Sprintf("GIT_CONFIG_KEY_%d", n)] = key
		env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", n)] = value
		n++
	}
	reset := map[string]bool{}
	for _, sec := range s.Secrets {
		for _, h := range sec.Hosts {
			if h.Injected || h.Auth != AuthBasic || !strings.EqualFold(h.Header, defaultHeader) {
				continue
			}
			key := "credential.https://" + h.Host + ".helper"
			if !reset[h.Host] {
				reset[h.Host] = true
				set(key, "")
			}
			set(key, "!"+strings.Join([]string{shellQuote(helper), GitCredentialCommand,
				"--host", shellQuote(h.Host), "--username", shellQuote(h.Username), "--secret", sec.Name}, " "))
		}
	}
	if n > 0 {
		env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
	}
	return env
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Values puts the values of secrets in the place of their names, and their names in the place of the values.
type Values struct{ fill, mask map[string]string }

func (s Secrets) Values() Values {
	v := Values{fill: map[string]string{}, mask: map[string]string{}}
	for _, sec := range s.Secrets {
		ref, placeholder := "${secrets."+sec.Name+"}", Placeholder(sec.Name)
		if sec.Value == "" || sec.Value == placeholder {
			v.fill[ref] = placeholder
			continue
		}
		v.fill[ref], v.fill[placeholder], v.mask[sec.Value] = sec.Value, sec.Value, placeholder
	}
	return v
}

func (v Values) Fill(s string) string { return replace(s, v.fill) }

func (v Values) Mask(s string) string { return replace(s, v.mask) }

func (s Secrets) InFile(audience string) bool {
	for _, c := range s.Credentials {
		if c.Audience == audience {
			return !c.Injected
		}
	}
	return false
}

func Environ(base []string, added ...map[string]string) []string {
	env := slices.Clone(base)
	for _, vars := range added {
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			env = append(env, k+"="+vars[k])
		}
	}
	return env
}

type Process struct {
	path, helper string
	set          map[string]bool
	names        map[string]bool
	seen         map[string]string
	values       Values
}

func NewProcess(path, helper string) *Process {
	return &Process{path: path, helper: helper, set: map[string]bool{}, names: map[string]bool{}, seen: map[string]string{}}
}

func (p *Process) Names() map[string]bool { return p.names }

func (p *Process) Values() Values { return p.values }

func (p *Process) Apply() error {
	s, err := Read(p.path)
	if err != nil {
		return err
	}
	vars := s.Env(p.helper)
	for k := range p.set {
		if _, ok := vars[k]; !ok {
			os.Unsetenv(k)
			delete(p.set, k)
		}
	}
	for k, v := range vars {
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("set %s: %w", k, err)
		}
		p.set[k] = true
	}
	for _, sec := range s.Secrets {
		p.names[sec.Name] = true
	}
	p.values = s.Values()
	maps.Copy(p.seen, p.values.mask)
	p.values.mask = maps.Clone(p.seen)
	return nil
}
