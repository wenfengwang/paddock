// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == GitCredentialCommand {
		if err := GitCredential(os.Args[2:], os.Getenv, os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestGitPushThroughHelper(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	execPath, err := exec.Command(git, "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git-http-backend not installed")
	}
	root := t.TempDir()
	repos := filepath.Join(root, "repos")
	run := func(env []string, dir string, args ...string) error {
		cmd := exec.Command(git, args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("git %s: %s", strings.Join(args, " "), out)
		}
		return err
	}
	base := []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	if err := run(base, root, "init", "-q", "--bare", filepath.Join(repos, "app.git")); err != nil {
		t.Fatal(err)
	}
	if err := run(base, filepath.Join(repos, "app.git"), "config", "http.receivepack", "true"); err != nil {
		t.Fatal(err)
	}

	const user, value = "x-access-token", "deploy-value-1"
	gitHandler := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + repos, "GIT_HTTP_EXPORT_ALL=1"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != value {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		gitHandler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ca := filepath.Join(root, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(srv.URL)

	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run(base, work, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(base, work, "add", "README"); err != nil {
		t.Fatal(err)
	}
	if err := run(base, work, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	secrets := Secrets{Secrets: []Secret{{Name: "DEPLOY_TOKEN", Value: value, Hosts: []Host{
		{Host: u.Host, Header: "Authorization", Auth: "basic", Username: user},
	}}}}
	b, err := json.Marshal(secrets)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "secrets.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	push := func(helper string) error {
		env := append(base, "GIT_SSL_CAINFO="+ca)
		if s, err := Read(path); err == nil {
			for k, v := range s.Env(helper) {
				env = append(env, k+"="+v)
			}
		}
		return run(env, work, "push", "-q", srv.URL+"/app.git", "main")
	}
	if err := push(""); err == nil {
		t.Fatal("push without the helper succeeded")
	}
	global := filepath.Join(root, ".gitconfig")
	if err := os.WriteFile(global, []byte("[credential]\n\thelper = \"!f() { echo username=someone; echo password=elsewhere; }; f\"\n\thelper = store --file="+filepath.Join(root, "stored")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := push(""); err == nil {
		t.Fatal("push with the global helper's credential succeeded")
	}
	if err := push(self); err != nil {
		t.Fatalf("push through the helper: %v", err)
	}
	if err := run(base, filepath.Join(repos, "app.git"), "rev-parse", "--verify", "-q", "refs/heads/main"); err != nil {
		t.Fatal("main not pushed")
	}
	if b, err := os.ReadFile(filepath.Join(root, "stored")); err == nil && strings.Contains(string(b), value) {
		t.Fatal("the global helper stored the secret")
	}
}
