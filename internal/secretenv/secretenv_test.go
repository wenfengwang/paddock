// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func secret(name, value string, injected bool) string {
	inj := "false"
	if injected {
		inj = "true"
	}
	return `{"name":"` + name + `","value":"` + value + `","hosts":[{"host":"api.example.com","header":"Authorization","auth":"bearer","injected":` + inj + `}]}`
}

func TestProcessApply(t *testing.T) {
	root := t.TempDir()
	path := Path(root)
	p := NewProcess(path, "")
	if err := p.Apply(); err != nil {
		t.Fatalf("no file: %v", err)
	}
	t.Setenv("PDK_TEST_A", "")
	t.Setenv("PDK_TEST_B", "")
	write(t, path, `{"credentials":[],"secrets":[`+secret("PDK_TEST_A", "paddock-placeholder-PDK_TEST_A", true)+`,`+secret("PDK_TEST_B", "b", false)+`]}`)
	if err := p.Apply(); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PDK_TEST_A") != "paddock-placeholder-PDK_TEST_A" || os.Getenv("PDK_TEST_B") != "b" {
		t.Fatalf("A=%q B=%q", os.Getenv("PDK_TEST_A"), os.Getenv("PDK_TEST_B"))
	}
	write(t, path, `{"secrets":[`+secret("PDK_TEST_A", "a2", false)+`]}`)
	if err := p.Apply(); err != nil {
		t.Fatal(err)
	}
	if _, set := os.LookupEnv("PDK_TEST_B"); set || os.Getenv("PDK_TEST_A") != "a2" {
		t.Fatalf("after the change A=%q B set %v", os.Getenv("PDK_TEST_A"), set)
	}
	if n := p.Names(); len(n) != 2 || !n["PDK_TEST_A"] || !n["PDK_TEST_B"] {
		t.Fatalf("names %v, want both names ever set", n)
	}
	write(t, path, `{"secrets":[`+secret("PDK_TEST_A", "a3", false)+`]}`)
	if err := p.Apply(); err != nil {
		t.Fatal(err)
	}
	v := p.Values()
	if got := v.Fill("paddock-placeholder-PDK_TEST_A paddock-placeholder-PDK_TEST_B"); got != "a3 paddock-placeholder-PDK_TEST_B" {
		t.Fatalf("Fill after the change = %q", got)
	}
	if got := v.Mask("a2 a3 b"); got != "paddock-placeholder-PDK_TEST_A paddock-placeholder-PDK_TEST_A paddock-placeholder-PDK_TEST_B" {
		t.Fatalf("Mask of replaced and unbound values = %q", got)
	}
	write(t, path, `not json`)
	if err := p.Apply(); err == nil {
		t.Fatal("a broken file applied")
	}
}

func TestEnviron(t *testing.T) {
	root := t.TempDir()
	write(t, Path(root), `{"secrets":[`+secret("TOKEN", "placeholder", true)+`]}`)
	environ := func(path, helper string, extra map[string]string) []string {
		s, err := Read(path)
		if err != nil {
			t.Fatal(err)
		}
		return Environ(os.Environ(), s.Env(helper), extra)
	}
	env := environ(Path(root), "", map[string]string{"TOKEN": "mine", "X": "1"})
	i, j := slices.Index(env, "TOKEN=placeholder"), slices.Index(env, "TOKEN=mine")
	if i < 0 || j < i || !slices.Contains(env, "X=1") {
		t.Fatalf("env %v", env[max(0, len(env)-3):])
	}
	if env := environ(filepath.Join(root, "none"), "/bin/paddockd", nil); len(env) != len(os.Environ()) {
		t.Fatal("a missing file added variables")
	}
}

func TestInFile(t *testing.T) {
	root := t.TempDir()
	write(t, Path(root), `{"credentials":[{"audience":"gateway","host":"gw.example.com","injected":true},{"audience":"models","host":"m.example.com","injected":false}]}`)
	s, err := Read(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if s.InFile("gateway") || !s.InFile("models") || s.InFile("other") {
		t.Fatalf("files of %+v", s.Credentials)
	}
}

func TestMarks(t *testing.T) {
	s := Secrets{Secrets: []Secret{
		{Name: "DEPLOY_TOKEN", Value: "d0", Hosts: []Host{
			{Host: "api.example.com", Header: "Authorization", Auth: "bearer", Injected: true},
			{Host: "git.example.com", Header: "Authorization", Auth: "basic", Username: "x-access-token"},
			{Host: "metrics.example.com", Header: "X-Api-Key", Auth: "raw"},
		}},
		{Name: "MIRROR_TOKEN", Value: "paddock-placeholder-MIRROR_TOKEN", Hosts: []Host{
			{Host: "mirror.example.com", Header: "Authorization", Auth: "basic", Username: "bot", Injected: true},
		}},
	}}
	want := map[string]string{
		"DEPLOY_TOKEN":       "d0",
		"MIRROR_TOKEN":       "paddock-placeholder-MIRROR_TOKEN",
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "credential.https://git.example.com.helper",
		"GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1":   "credential.https://git.example.com.helper",
		"GIT_CONFIG_VALUE_1": "!'/opt/paddock/paddockd' git-credential --host 'git.example.com' --username 'x-access-token' --secret DEPLOY_TOKEN",
	}
	if got := s.Env("/opt/paddock/paddockd"); !maps.Equal(got, want) {
		t.Fatalf("Env = %v", got)
	}
	if got := s.Env(""); !maps.Equal(got, s.Vars()) {
		t.Fatalf("Env without a helper = %v", got)
	}
	v := s.Values()
	if got := v.Fill("Bearer paddock-placeholder-DEPLOY_TOKEN paddock-placeholder-MIRROR_TOKEN"); got != "Bearer d0 paddock-placeholder-MIRROR_TOKEN" {
		t.Fatalf("Fill = %q", got)
	}
	if got := v.Mask("Bearer d0"); got != "Bearer paddock-placeholder-DEPLOY_TOKEN" {
		t.Fatalf("Mask = %q", got)
	}
}

func TestGitHelperPerHost(t *testing.T) {
	s := Secrets{Secrets: []Secret{
		{Name: "GIT_TOKEN", Value: "g0", Hosts: []Host{
			{Host: "git.example.com", Header: "authorization", Auth: "basic", Username: "x-access-token"},
			{Host: "mirror.example.com", Header: "Authorization", Auth: "basic", Username: "bot"},
		}},
		{Name: "PROXY_TOKEN", Value: "p0", Hosts: []Host{
			{Host: "git.example.com", Header: "Proxy-Authorization", Auth: "basic", Username: "proxy"},
		}},
	}}
	want := map[string]string{
		"GIT_TOKEN":          "g0",
		"PROXY_TOKEN":        "p0",
		"GIT_CONFIG_COUNT":   "4",
		"GIT_CONFIG_KEY_0":   "credential.https://git.example.com.helper",
		"GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1":   "credential.https://git.example.com.helper",
		"GIT_CONFIG_VALUE_1": "!'/opt/paddock/paddockd' git-credential --host 'git.example.com' --username 'x-access-token' --secret GIT_TOKEN",
		"GIT_CONFIG_KEY_2":   "credential.https://mirror.example.com.helper",
		"GIT_CONFIG_VALUE_2": "",
		"GIT_CONFIG_KEY_3":   "credential.https://mirror.example.com.helper",
		"GIT_CONFIG_VALUE_3": "!'/opt/paddock/paddockd' git-credential --host 'mirror.example.com' --username 'bot' --secret GIT_TOKEN",
	}
	if got := s.Env("/opt/paddock/paddockd"); !maps.Equal(got, want) {
		t.Fatalf("Env = %v", got)
	}
}

func TestValuesOfPrefixNames(t *testing.T) {
	v := Secrets{Secrets: []Secret{{Name: "A", Value: "one"}, {Name: "AB", Value: "two"}}}.Values()
	if got := v.Fill("paddock-placeholder-AB paddock-placeholder-A"); got != "two one" {
		t.Fatalf("Fill = %q", got)
	}
	if got := (Values{}).Fill("paddock-placeholder-A"); got != "paddock-placeholder-A" {
		t.Fatalf("zero Fill = %q", got)
	}
}

func TestValuesFillSecretRefs(t *testing.T) {
	v := Secrets{Secrets: []Secret{{Name: "PLAIN", Value: "real"}, {Name: "BOUND", Value: "paddock-placeholder-BOUND"}}}.Values()
	if got := v.Fill("${secrets.PLAIN} ${secrets.BOUND} ${secrets.OTHER}"); got != "real paddock-placeholder-BOUND ${secrets.OTHER}" {
		t.Fatalf("Fill = %q", got)
	}
}

func TestGitCredential(t *testing.T) {
	env := map[string]string{"DEPLOY_TOKEN": "d0"}
	args := []string{"--host", "git.example.com", "--username", "x-access-token", "--secret", "DEPLOY_TOKEN"}
	for _, c := range []struct {
		name, action, in, want string
	}{
		{"get", "get", "protocol=https\nhost=git.example.com\npath=org/repo.git\n\n", "username=x-access-token\npassword=d0\n"},
		{"another host", "get", "protocol=https\nhost=other.example.com\n\n", ""},
		{"http", "get", "protocol=http\nhost=git.example.com\n\n", ""},
		{"store", "store", "protocol=https\nhost=git.example.com\nusername=x\npassword=y\n\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out strings.Builder
			if err := GitCredential(append(slices.Clone(args), c.action), func(k string) string { return env[k] }, strings.NewReader(c.in), &out); err != nil {
				t.Fatal(err)
			}
			if out.String() != c.want {
				t.Fatalf("answer %q, want %q", out.String(), c.want)
			}
		})
	}
	if err := GitCredential([]string{"get"}, os.Getenv, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("no host or secret answered")
	}
}
