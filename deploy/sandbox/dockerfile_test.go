// SPDX-License-Identifier: AGPL-3.0-only

package sandbox_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func TestImageLeavesTheMemoryRootToTheSeed(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(b)
	if strings.Contains(dockerfile, "/home/user/.paddock/memory") {
		t.Fatal("the Dockerfile creates /home/user/.paddock/memory; leave it to the wake")
	}
	for _, dir := range []string{"/home/user/workspace", "/home/user/.paddock/sessions"} {
		if !strings.Contains(dockerfile, dir) {
			t.Errorf("the Dockerfile does not create %s", dir)
		}
	}
}

func TestImageCarriesTheHarnessSandboxTools(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{"bubblewrap", "socat"} {
		if !strings.Contains(string(b), " "+pkg+" ") {
			t.Errorf("the Dockerfile does not install %s, which the workspace and read_only modes need", pkg)
		}
	}
}

func TestImageCarriesTheGitHubCLI(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), " gh ") {
		t.Error("the Dockerfile does not install gh, the GitHub CLI coding agents use")
	}
}

func TestImageGivesPaddocksDirectoriesToRoot(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(b)
	if !strings.Contains(dockerfile, "chown -R root:root /opt/paddock /var/lib/paddock /etc/paddock") ||
		!strings.Contains(dockerfile, "chmod -R go-w /opt/paddock /var/lib/paddock /etc/paddock") {
		t.Error("the Dockerfile does not leave /opt/paddock, /var/lib/paddock and /etc/paddock to root")
	}
	for _, line := range strings.Split(dockerfile, "\n") {
		if !strings.Contains(line, "user:user") {
			continue
		}
		for _, dir := range []string{"/opt/paddock", "/var/lib/paddock", "/etc/paddock"} {
			if strings.Contains(line, dir) {
				t.Errorf("the Dockerfile gives %s to the user: %s", dir, strings.TrimSpace(line))
			}
		}
	}
}

func aptPackages(t *testing.T, text, install string) map[string]bool {
	t.Helper()
	i := strings.Index(text, install)
	if i < 0 {
		t.Fatalf("no %q", install)
	}
	var cmd strings.Builder
	for _, l := range strings.Split(text[i+len(install):], "\n") {
		more := strings.HasSuffix(l, "\\")
		cmd.WriteString(strings.TrimSuffix(l, "\\") + " ")
		if !more {
			break
		}
	}
	line, _, _ := strings.Cut(cmd.String(), "&&")
	pkgs := map[string]bool{}
	for _, f := range strings.Fields(line) {
		pkgs[f] = true
	}
	return pkgs
}

func TestSSHMachineSetupMatchesTheImage(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(b)
	b, err = os.ReadFile(filepath.Join(repoRoot(), "deploy", "ssh", "setup-machine.sh"))
	if err != nil {
		t.Fatal(err)
	}
	setup := string(b)
	machine := aptPackages(t, setup, "apt-get install -y -q --no-install-recommends")
	for pkg := range aptPackages(t, dockerfile, "apt-get install -y --no-install-recommends") {
		if !machine[pkg] {
			t.Errorf("setup-machine.sh does not install %s, which the image has", pkg)
		}
	}
	for _, pkg := range []string{"openssh-server", "sudo"} {
		if !machine[pkg] {
			t.Errorf("setup-machine.sh does not install %s", pkg)
		}
	}
	i := strings.Index(dockerfile, "NODE_VERSION=")
	if i < 0 {
		t.Fatal("the Dockerfile sets no NODE_VERSION")
	}
	node := strings.Fields(dockerfile[i+len("NODE_VERSION="):])[0]
	if !strings.Contains(setup, "\nnode_version="+node+"\n") {
		t.Errorf("setup-machine.sh does not install Node.js %s, the image's", node)
	}
	for _, want := range []string{
		"chown -R root:root /opt/paddock /etc/paddock",
		"chmod -R go-w /opt/paddock /etc/paddock",
		"chown root:root /var/lib/paddock /var/lib/paddock/log /var/lib/paddock/run",
		"chmod go-w /var/lib/paddock /var/lib/paddock/log /var/lib/paddock/run",
		"mkdir -p /home/user/workspace /home/user/.paddock/sessions",
	} {
		if !strings.Contains(setup, want) {
			t.Errorf("setup-machine.sh does not run %q", want)
		}
	}
	for _, l := range strings.Split(setup, "\n") {
		if strings.Contains(l, " -R ") && strings.Contains(l, "/var/lib/paddock") {
			t.Errorf("setup-machine.sh recurses over /var/lib/paddock, taking back the daemon's hold socket on a rerun: %q", l)
		}
	}
	if strings.Contains(setup, "/home/user/.paddock/memory") {
		t.Error("setup-machine.sh creates /home/user/.paddock/memory; leave it to the wake")
	}
	if out, err := exec.Command("bash", "-n", filepath.Join(repoRoot(), "deploy", "ssh", "setup-machine.sh")).CombinedOutput(); err != nil {
		t.Errorf("bash -n setup-machine.sh: %v: %s", err, out)
	}
}

func TestSSHMachineSetupStopsAtAnOldGit(t *testing.T) {
	if _, err := exec.LookPath("dpkg"); err != nil {
		t.Skip("setup-machine.sh compares versions with dpkg")
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "ssh", "setup-machine.sh"))
	if err != nil {
		t.Fatal(err)
	}
	setup := strings.NewReplacer("[[ $EUID -eq 0 ]]", "true", ". /etc/os-release", "ID=debian").Replace(string(b))
	const old = "setup-machine: this machine gets git 1:2.30.2-1+deb11u2, and paddock needs 2.34 or newer: use Debian 12 or Ubuntu 22.04, or newer\n"
	for name, tc := range map[string]struct{ known, latest, said, calls string }{
		"an old one":                    {known: "1:2.30.2-1+deb11u2", latest: "1:2.30.2-1+deb11u2", said: old},
		"an old one, before any update": {known: "(none)", latest: "1:2.30.2-1+deb11u2", said: old, calls: "update\n"},
		"a new one":                     {known: "1:2.34.1-1ubuntu1", latest: "1:2.34.1-1ubuntu1", calls: "update\ninstall\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, text := range map[string]string{
				"known":     tc.known,
				"latest":    tc.latest,
				"apt-cache": "#!/bin/sh\necho \"  Candidate: $(cat " + dir + "/known)\"\n",
				"apt-get":   "#!/bin/sh\necho $1 >>" + dir + "/calls\n[ $1 = update ] && cp " + dir + "/latest " + dir + "/known\n",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", setup, "setup-machine.sh", dir+"/known", dir+"/known", "paddock", "ssh-ed25519 AAAA")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if err == nil || string(calls) != tc.calls || !strings.HasSuffix(string(out), tc.said) {
				t.Errorf("%v after apt-get %q: %s", err, calls, out)
			}
		})
	}
}
