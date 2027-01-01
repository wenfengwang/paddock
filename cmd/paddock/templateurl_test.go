// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestParseTemplateURL(t *testing.T) {
	const repo = "https://github.com/acme/agents"
	for raw, want := range map[string]templateURL{
		repo:                            {repo, "HEAD", "."},
		repo + ".git/":                  {repo, "HEAD", "."},
		repo + "/tree/v1":               {repo, "v1", "."},
		repo + "/tree/main/a/b%20c?x=1": {repo, "main", "a/b c"},
	} {
		if got, err := parseTemplateURL(raw); err != nil || got != want {
			t.Errorf("%s: %+v %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "x", "http://github.com/a/b", "https://u:p@github.com/a/b", "https://example.com/a/b", "https://github.com/a",
		repo + "/tree", repo + "/blob/main/paddock.yaml", repo + "/tree/main/../x", repo + "/tree/main/%2e%2e/x"} {
		if got, err := parseTemplateURL(raw); err == nil {
			t.Errorf("%q: %+v", raw, got)
		}
	}
}

func gitHub(t *testing.T, files, links map[string]string) {
	t.Helper()
	dir := writeFiles(t, files)
	for name, target := range links {
		if err := os.Symlink(target, dir+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--no-verify", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+dir+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/agents")
}

func TestAgentsCreateFromURL(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/projects/prj_test/templates/repo-explainer/versions", 200, versionJSON)
	f.on("POST /v1/projects/prj_test/agents", 200, agentJSON)
	gitHub(t, map[string]string{"a/b/paddock.yaml": templateYAML("repo-explainer") + "instructions: AGENTS.md\n", "a/b/AGENTS.md": "Explain.\n", "other/x": "x"},
		map[string]string{"out": "/"})
	const url = "https://github.com/acme/agents/tree/main/a/b"
	if r := run(t, "agents", "create", "--url", url, "--metadata", "n=3"); r.code != 0 || r.stderr != "" {
		t.Fatalf("create: %+v", r)
	}
	requests := f.requests()
	if len(requests) != 2 {
		t.Fatalf("requests: %+v", requests)
	}
	if got := sentTo(t, requests[0]); got.paths() != "AGENTS.md paddock.yaml" || len(got.message) != 1 || got.message[0] != url {
		t.Fatalf("sent %s with the message %q", got.paths(), got.message)
	}
	var body struct {
		Template string
		Metadata map[string]any
	}
	if err := json.Unmarshal([]byte(requests[1].body), &body); err != nil || body.Template != "repo-explainer@1" || body.Metadata["n"] != 3.0 {
		t.Fatalf("agent: %s", requests[1].body)
	}

	const tree = "https://github.com/acme/agents/tree/"
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--url", tree + "main/other"}, 1, "has no paddock.yaml"},
		{[]string{"--url", tree + "main/none"}, 1, "has no directory none at main"},
		{[]string{"--url", tree + "main/out"}, 1, "link out of the repository"},
		{[]string{"--url", tree + "gone/a/b"}, 1, "fetch https://github.com/acme/agents at gone: "},
		{[]string{"--url", "https://example.com/a/b"}, 2, "want https://github.com/"},
		{[]string{"--url", url, "--template", "x"}, 2, "--template or --url, not both"},
		{[]string{"--url", url, "--metadata", "n"}, 2, "want K=V"},
	} {
		if r := run(t, append([]string{"agents", "create"}, c.args...)...); r.code != c.code || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v: %+v", c.args, r)
		}
	}
	if n := len(f.requests()); n != 2 {
		t.Errorf("%d requests after the refused creates", n)
	}
}
