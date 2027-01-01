// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fakeE2B = `#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$FAKE_E2B_LOG"
if [[ "${E2B_API_KEY:-}" == "$FAKE_E2B_WANT_KEY" ]]; then echo key-ok >>"$FAKE_E2B_LOG"; fi
case "$*" in
  *"template create"*)
    prev=""
    for a in "$@"; do
      if [[ "$prev" == --path ]]; then ls "$a" >>"$FAKE_E2B_LOG"; fi
      prev="$a"
    done
    echo "Template created" ;;
  *"template list"*)
    echo '[{"templateId":"other1","names":["team/other"]},{"templateId":"tpl123","names":["team/'"$FAKE_E2B_NAME"'"]}]' ;;
esac
`

type buildRun struct {
	out     string
	err     error
	config  string
	release string
	log     string
}

func runBuild(t *testing.T, key string, args ...string) buildRun {
	t.Helper()
	dir := t.TempDir()
	r := buildRun{
		config:  filepath.Join(dir, "config"),
		release: filepath.Join(dir, "releases"),
		log:     filepath.Join(dir, "e2b.log"),
	}
	if err := os.Mkdir(r.config, 0o700); err != nil {
		t.Fatal(err)
	}
	if key != "" {
		if err := os.WriteFile(filepath.Join(r.config, "e2bapikey"), []byte(key+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte(fakeE2B), 0o755); err != nil {
		t.Fatal(err)
	}
	name := "paddock-sandbox"
	for i, a := range args {
		if a == "--name" && i+1 < len(args) {
			name = args[i+1]
		}
	}
	cmd := exec.Command("bash", append([]string{"build-sandbox-image.sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PADDOCK_CONFIG_DIR="+r.config,
		"PADDOCK_RELEASE_DIR="+r.release,
		"FAKE_E2B_LOG="+r.log,
		"FAKE_E2B_WANT_KEY="+key,
		"FAKE_E2B_NAME="+name,
	)
	b, err := cmd.CombinedOutput()
	r.out, r.err = string(b), err
	return r
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBuildSandboxImage(t *testing.T) {
	const key = "e2b_secret_value"
	r := runBuild(t, key, "--name", "paddock-test", "--version", "1.2.3")
	if r.err != nil {
		t.Fatalf("build-sandbox-image.sh: %v\n%s", r.err, r.out)
	}
	if strings.Contains(r.out, key) {
		t.Fatalf("output leaks the E2B key:\n%s", r.out)
	}

	log := readFile(t, r.log)
	if strings.Contains(log, key) {
		t.Fatalf("the key was passed as an argument:\n%s", log)
	}
	if strings.Count(log, "key-ok") != 2 {
		t.Fatalf("E2B_API_KEY did not reach both CLI calls:\n%s", log)
	}
	for _, want := range []string{
		"@e2b/cli@",
		"template create paddock-test",
		"--dockerfile Dockerfile",
		"--cpu-count 2",
		"--memory-mb 4096",
		"template list --format json",
		"harness-versions.json",
		"paddockd",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("E2B CLI calls lack %q:\n%s", want, log)
		}
	}

	if got := readFile(t, filepath.Join(r.config, "sandbox-image")); got != "tpl123\n" {
		t.Fatalf("config/sandbox-image = %q, want the template ID", got)
	}
	if got := readFile(t, filepath.Join(r.config, "daemon-release-version")); got != "1.2.3\n" {
		t.Fatalf("config/daemon-release-version = %q, want 1.2.3", got)
	}

	bin := filepath.Join(r.release, "paddockd", "1.2.3", "paddockd")
	st, err := os.Stat(bin)
	if err != nil || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("release binary %s: %v, mode %v", bin, err, st)
	}
	head := readFile(t, bin)[:20]
	if !strings.HasPrefix(head, "\x7fELF") || head[4] != 2 || head[18] != 0x3e {
		t.Fatalf("release binary is not a 64-bit x86-64 ELF")
	}
}

func TestBuildSandboxImageDefaultVersion(t *testing.T) {
	r := runBuild(t, "k")
	if r.err != nil {
		t.Fatalf("build-sandbox-image.sh: %v\n%s", r.err, r.out)
	}
	if !strings.Contains(readFile(t, r.log), "template create paddock-sandbox") {
		t.Fatal("the default template name is not paddock-sandbox")
	}
	v := strings.TrimSpace(readFile(t, filepath.Join(r.config, "daemon-release-version")))
	if !strings.HasPrefix(v, "0.1.") || len(v) != len("0.1.20261114120000") {
		t.Fatalf("default version = %q, want 0.1.<UTC timestamp>", v)
	}
}

func TestBuildSandboxImageErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		args []string
		want string
	}{
		{"missing key", "", nil, "e2bapikey is missing or empty"},
		{"unknown flag", "k", []string{"--bogus"}, "unknown argument --bogus"},
		{"flag without value", "k", []string{"--name"}, "--name needs a value"},
		{"bad name", "k", []string{"--name", "Bad Name"}, "lowercase letters"},
		{"bad version", "k", []string{"--version", "1/2"}, "version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runBuild(t, tc.key, tc.args...)
			if r.err == nil {
				t.Fatalf("succeeded, want an error:\n%s", r.out)
			}
			if !strings.Contains(r.out, tc.want) {
				t.Fatalf("output lacks %q:\n%s", tc.want, r.out)
			}
			if _, err := os.Stat(r.log); err == nil {
				t.Fatal("the E2B CLI ran despite the error")
			}
		})
	}
}

const fakeInstaBox = `#!/usr/bin/env bash
set -euo pipefail
printf '%s %s\n' "$(basename "$0")" "$*" >>"$FAKE_E2B_LOG"
if [[ "${INSTABOX_API_KEY:-}" == "$FAKE_E2B_WANT_KEY" ]]; then echo key-ok >>"$FAKE_E2B_LOG"; fi
case "$(basename "$0") $*" in
  "docker build"*)
    prev=""
    for a in "$@"; do
      if [[ "$prev" == -f ]]; then ls "$(dirname "$a")" >>"$FAKE_E2B_LOG"; fi
      prev="$a"
    done ;;
  *"snapshot import"*)
    echo '{"snapshot":{"id":"sn_fake1","name":"x"},"verified":true}' ;;
esac
`

func runInstaBoxBuild(t *testing.T, key string, args ...string) buildRun {
	t.Helper()
	dir := t.TempDir()
	r := buildRun{config: filepath.Join(dir, "config"), release: filepath.Join(dir, "releases"), log: filepath.Join(dir, "calls.log")}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker", "npx"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeInstaBox), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", append([]string{"build-sandbox-image.sh", "--provider", "instabox"}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PADDOCK_CONFIG_DIR="+r.config,
		"PADDOCK_RELEASE_DIR="+r.release,
		"FAKE_E2B_LOG="+r.log,
		"FAKE_E2B_WANT_KEY="+key,
		"INSTABOX_API_KEY="+key,
	)
	b, err := cmd.CombinedOutput()
	r.out, r.err = string(b), err
	return r
}

func TestBuildSandboxImageForInstaBox(t *testing.T) {
	const key = "ibk_secret_value"
	r := runInstaBoxBuild(t, key, "--image-ref", "registry.example/paddock-sandbox:1.2.3", "--version", "1.2.3")
	if r.err != nil {
		t.Fatalf("build-sandbox-image.sh: %v\n%s", r.err, r.out)
	}
	log := readFile(t, r.log)
	if strings.Contains(r.out, key) || strings.Contains(log, "npx "+key) || strings.Contains(log, " "+key) {
		t.Fatalf("the key leaked into the output or the arguments:\n%s\n%s", r.out, log)
	}
	for _, want := range []string{
		"docker build --platform linux/amd64 -t registry.example/paddock-sandbox:1.2.3",
		"harness-versions.json",
		"paddockd",
		"docker push registry.example/paddock-sandbox:1.2.3",
		"npx --yes instabox@",
		"snapshot import registry.example/paddock-sandbox:1.2.3 --name paddock-sandbox-1.2.3 --no-entrypoint --json",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("calls lack %q:\n%s", want, log)
		}
	}
	if !strings.Contains(log, "npx --yes instabox@0.8.443 snapshot import") || !strings.Contains(log[strings.Index(log, "npx --yes instabox"):], "key-ok") {
		t.Fatalf("INSTABOX_API_KEY did not reach the import:\n%s", log)
	}
	if got := readFile(t, filepath.Join(r.config, "instabox-sandbox-image")); got != "sn_fake1\n" {
		t.Fatalf("config/instabox-sandbox-image = %q", got)
	}
	if got := readFile(t, filepath.Join(r.config, "instabox-image-ref")); got != "registry.example/paddock-sandbox:1.2.3\n" {
		t.Fatalf("config/instabox-image-ref = %q", got)
	}
	if _, err := os.Stat(filepath.Join(r.config, "sandbox-image")); err == nil {
		t.Fatal("the InstaBox build overwrote the E2B template ID")
	}
	if _, err := os.Stat(filepath.Join(r.release, "paddockd", "1.2.3", "paddockd")); err != nil {
		t.Fatal(err)
	}

	r = runInstaBoxBuild(t, key)
	if r.err == nil || !strings.Contains(r.out, "needs --image-ref") {
		t.Fatalf("a build without --image-ref: %v\n%s", r.err, r.out)
	}
	r = runBuild(t, "k", "--provider", "docker")
	if r.err == nil || !strings.Contains(r.out, "--provider must be e2b or instabox") {
		t.Fatalf("an unknown provider: %v\n%s", r.err, r.out)
	}
}
