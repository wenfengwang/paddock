// SPDX-License-Identifier: AGPL-3.0-only

package sandbox_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const e2bProfile = `if [ "${PS1-}" ]; then
  if [ "$(id -u)" -eq 0 ]; then
    PS1='# '
  else
    # PS1='\h:$PWD\$ '
    PS1='$ '
  fi
fi
export PS1='\w $ '
if [ -f ~/.bashrc ]; then source ~/.bashrc; fi; if [ -f ~/.profile ]; then source ~/.profile; fi
`

const e2bPrompt = "export PS1='\\w $ '\n"

const bashrc = `case $- in *i*) ;; *) return;; esac
shopt -s histappend
[[ -f ~/.x ]] && echo x
PS1='\u@\h:\w\$ '
`

func rewriteProfile(t *testing.T, files map[string]string) (string, string, error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("posix-profile.sh runs in the Linux image")
	}
	dir := t.TempDir()
	var args []string
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, p)
	}
	var stderr bytes.Buffer
	cmd := exec.Command("sh", append([]string{filepath.Join(repoRoot(), "deploy", "sandbox", "posix-profile.sh")}, args...)...)
	cmd.Stderr = &stderr
	err := cmd.Run()
	return dir, stderr.String(), err
}

func TestPosixProfileRewritesTheE2BLines(t *testing.T) {
	dir, stderr, err := rewriteProfile(t, map[string]string{"profile": e2bProfile, "prompt.sh": e2bPrompt})
	if err != nil {
		t.Fatalf("posix-profile.sh: %v\n%s", err, stderr)
	}
	profile, err := os.ReadFile(filepath.Join(dir, "profile"))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := os.ReadFile(filepath.Join(dir, "prompt.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(profile), string(prompt)} {
		if strings.Contains(text, "source ") || strings.Contains(text, `\w`) {
			t.Fatalf("bash-only lines are left:\n%s", text)
		}
		if !strings.Contains(text, `export PS1='$PWD $ '`) {
			t.Fatalf("the prompt is not rewritten:\n%s", text)
		}
	}
	if !strings.Contains(string(profile), `if [ -n "$BASH_VERSION" ] && [ -f ~/.bashrc ]; then . ~/.bashrc; fi; if [ -f ~/.profile ]; then . ~/.profile; fi`) {
		t.Fatalf("the rc lines are not rewritten:\n%s", profile)
	}

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte(bashrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("PATH=\"$HOME/bin:$PATH\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, env := range [][]string{{}, {"PS1=$ "}} {
		var out, errOut bytes.Buffer
		cmd := exec.Command("sh", "-c", `. "$1" && . "$2" && true`, "sh", filepath.Join(dir, "profile"), filepath.Join(dir, "prompt.sh"))
		cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin"}, env...)
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil || out.Len() != 0 || errOut.Len() != 0 {
			t.Fatalf("sh with the rewritten profile %v: %v\nstdout: %q\nstderr: %q", env, err, out.String(), errOut.String())
		}
	}
}

func TestPosixProfileFailsOnBashOnlyLines(t *testing.T) {
	for name, text := range map[string]string{
		"a prompt escape":     "export PS1='\\u@\\h $ '\n",
		"a bash test":         "[[ -f ~/.x ]] && . ~/.x\n",
		"shopt":               "shopt -s histappend\n",
		"an unguarded bashrc": "[ -f ~/.bashrc ] && . ~/.bashrc\n",
	} {
		_, stderr, err := rewriteProfile(t, map[string]string{"profile": text})
		if err == nil || !strings.Contains(stderr, "bash-only lines are left") {
			t.Errorf("%s: the rewrite passed: %v %q", name, err, stderr)
		}
	}
}

func TestPosixProfileSkipsMissingFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("posix-profile.sh runs in the Linux image")
	}
	cmd := exec.Command("sh", filepath.Join(repoRoot(), "deploy", "sandbox", "posix-profile.sh"), filepath.Join(t.TempDir(), "missing"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("posix-profile.sh with no files: %v\n%s", err, out)
	}
}

func TestImageRunsThePosixProfileRewrite(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "sh /tmp/posix-profile.sh /etc/profile /etc/profile.d/prompt.sh") {
		t.Error("the Dockerfile does not run posix-profile.sh on /etc/profile")
	}
	script, err := os.ReadFile(filepath.Join(repoRoot(), "scripts", "build-sandbox-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `"$root/deploy/sandbox/posix-profile.sh"`) {
		t.Error("build-sandbox-image.sh does not put posix-profile.sh in the build context")
	}
}
