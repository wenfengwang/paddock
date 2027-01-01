// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var platforms = []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64"}

func fakeBinary(bin, version string) string {
	if bin == "paddockd" {
		return "#!/bin/sh\necho " + version + "\n"
	}
	return "#!/bin/sh\necho paddock " + version + "\n"
}

func writeRelease(t *testing.T, dir, version string, corrupt string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, bin := range []string{"paddock", "paddockd"} {
		for _, p := range platforms {
			name := bin + "-" + p
			data := fakeBinary(bin, version)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			if bin == corrupt {
				data = "something else"
			}
			lines = append(lines, fmt.Sprintf("%x  %s", sha256.Sum256([]byte(data)), name))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func releases(t *testing.T, latest string, corrupt string, others ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, v := range append([]string{latest}, others...) {
		writeRelease(t, filepath.Join(root, "paddock", "v"+v), v, corrupt)
	}
	if err := os.WriteFile(filepath.Join(root, "paddock", "latest.json"), []byte(`{"version": "`+latest+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func install(t *testing.T, root string, path string, env ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = append([]string{
		"PATH=" + path + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + home,
		"PADDOCK_INSTALL_URL=" + srv.URL,
	}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func checkInstalled(t *testing.T, dir, version string) {
	t.Helper()
	for _, bin := range []string{"paddock", "paddockd"} {
		path := filepath.Join(dir, bin)
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("installed %s: %v, %v", bin, err, info)
		}
		if got, err := exec.Command(path, "version").Output(); err != nil || string(got) != fakeBinary(bin, version)[len("#!/bin/sh\necho "):] {
			t.Fatalf("the installed %s prints %q, %v", bin, got, err)
		}
	}
}

func TestInstallScriptShellcheck(t *testing.T) {
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not installed")
	}
	if out, err := exec.Command(sc, "-s", "sh", "install.sh").CombinedOutput(); err != nil {
		t.Fatalf("shellcheck: %v\n%s", err, out)
	}
}

func TestInstallScript(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the install script runs on macOS and Linux")
	}
	root := releases(t, "0.0.2", "", "0.0.1")
	dir := t.TempDir()
	out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+dir)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	checkInstalled(t, dir, "0.0.2")
	for _, want := range []string{"Downloading paddock 0.0.2", "Checksum verified: SHA-256 matches SHA256SUMS", "Installed paddock 0.0.2", filepath.Join(dir, "paddock"), filepath.Join(dir, "paddockd"), "paddock auth login --url URL", "PATH"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	for _, v := range []string{"0.0.1", "v0.0.1"} {
		other := t.TempDir()
		out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+other, "PADDOCK_VERSION="+v)
		if err != nil {
			t.Fatalf("install %s: %v\n%s", v, err, out)
		}
		checkInstalled(t, other, "0.0.1")
		if !strings.Contains(out, "Installed paddock 0.0.1") {
			t.Errorf("install %s: output lacks the version:\n%s", v, out)
		}
	}

	if out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+t.TempDir(), "PADDOCK_VERSION=0.0.1/../x"); err == nil || !strings.Contains(out, "invalid version") {
		t.Fatalf("an invalid version was accepted: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "paddock", "latest.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+t.TempDir()); err == nil || !strings.Contains(out, "names no version") {
		t.Fatalf("a latest.json without a version was accepted: %v\n%s", err, out)
	}

	missing := t.TempDir()
	if out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+missing, "PADDOCK_VERSION=0.0.9"); err == nil || !strings.Contains(out, "v0.0.9") {
		t.Fatalf("a missing version was accepted: %v\n%s", err, out)
	}
}

func TestInstallScriptDefaultsToLocalBin(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the install script runs on macOS and Linux")
	}
	if fi, err := os.Stat("/usr/local/bin"); err == nil && fi.IsDir() {
		if f, err := os.CreateTemp("/usr/local/bin", ".paddock-install-test"); err == nil {
			f.Close()
			os.Remove(f.Name())
			t.Skip("/usr/local/bin is writable here, so the script would install there")
		}
	}
	root := releases(t, "0.0.1", "")
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PADDOCK_INSTALL_URL=" + srv.URL}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	checkInstalled(t, filepath.Join(home, ".local", "bin"), "0.0.1")
}

func TestInstallScriptRefusesABadChecksum(t *testing.T) {
	for _, corrupt := range []string{"paddock", "paddockd"} {
		root := releases(t, "0.0.1", corrupt)
		dir := t.TempDir()
		out, err := install(t, root, "", "PADDOCK_INSTALL_DIR="+dir)
		if err == nil || !strings.Contains(out, "checksum mismatch for "+corrupt+"-") {
			t.Fatalf("a bad checksum of %s was accepted: %v\n%s", corrupt, err, out)
		}
		for _, bin := range []string{"paddock", "paddockd"} {
			if _, err := os.Stat(filepath.Join(dir, bin)); err == nil {
				t.Fatalf("%s installed although %s had a bad checksum", bin, corrupt)
			}
		}
	}
}

func TestInstallScriptRefusesAnUnknownPlatform(t *testing.T) {
	root := releases(t, "0.0.1", "")
	for _, c := range []struct{ s, m, want string }{
		{"FreeBSD", "amd64", "FreeBSD"},
		{"Linux", "riscv64", "riscv64"},
	} {
		fake := t.TempDir()
		script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in -s) echo %s ;; -m) echo %s ;; esac\n", c.s, c.m)
		if err := os.WriteFile(filepath.Join(fake, "uname"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		out, err := install(t, root, fake, "PADDOCK_INSTALL_DIR="+dir)
		if err == nil || !strings.Contains(out, c.want) {
			t.Fatalf("%s/%s was accepted: %v\n%s", c.s, c.m, err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "paddock")); err == nil {
			t.Fatalf("%s/%s: installed", c.s, c.m)
		}
	}
}
