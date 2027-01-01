// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

type testFile map[string]any

func key32(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func newTestFile(t *testing.T, httpAddr, grpcAddr, databaseURL string) testFile {
	t.Helper()
	secret := make([]byte, 32)
	rand.Read(secret)
	return testFile{
		"deployment": map[string]any{"name": "local", "public_url": BaseURL(httpAddr)},
		"database":   map[string]any{"url": databaseURL},
		"keys": map[string]any{"token": []string{key32(t)}, "runtime": []string{key32(t)}, "encryption": key32(t),
			"deployment_secret": base64.RawURLEncoding.EncodeToString(secret)},
		"server":  map[string]any{"listen": map[string]any{"http": httpAddr, "grpc": grpcAddr}},
		"gateway": map[string]any{"public_addr": "gateway.example.com:443"},
		"models": map[string]any{
			"public_url": BaseURL(httpAddr) + "/models",
			"providers":  []any{map[string]any{"name": "corp", "protocols": []any{"anthropic", "openai"}, "base_url": "https://llm.corp.example", "api_key": "k"}},
			"catalog": map[string]any{"claude-sonnet-5-5": map[string]any{"provider": "corp"}, "claude-opus-5-5": map[string]any{"provider": "corp"},
				"claude-does-not-start": map[string]any{"provider": "corp"}},
		},
		"sandbox": map[string]any{"providers": []any{map[string]any{"name": "local", "kind": "local", "default": true}}},
	}
}

func (f testFile) section(name string) map[string]any { return f[name].(map[string]any) }

func (f testFile) secrets() []string {
	k := f.section("keys")
	return []string{k["token"].([]string)[0], k["runtime"].([]string)[0], k["encryption"].(string), k["deployment_secret"].(string)}
}

func (f testFile) write(t *testing.T, dir string) string {
	t.Helper()
	b, err := yaml.Marshal(map[string]any(f))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, config.FileName)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadTestFile(t *testing.T, path string) *config.File {
	t.Helper()
	f, err := config.Load(path, config.RoleServer)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestStarterFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	path := filepath.Join(dir, config.FileName)
	created, err := EnsureConfig(path)
	if err != nil || !created {
		t.Fatalf("EnsureConfig = %v, %v", created, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the starter file: %v, %v", fi, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "  # providers:\n  #   - { name: anthropic, protocols: [anthropic]") {
		t.Errorf("the starter file lacks the commented provider:\n%s", b)
	}
	f := loadTestFile(t, path)
	if f.Database.URL.Set() || f.Database.Embedded.Port == 0 || len(f.Database.Embedded.Password.Value()) != 48 ||
		len(f.Keys.DeploymentSecret.Value()) != 43 || f.Keys.Token.Keys().Empty() || f.Keys.Runtime.Keys().Empty() || len(f.Keys.Encryption.Bytes()) != 32 {
		t.Fatalf("the starter file's keys: %+v", f)
	}
	if f.Server.Listen.HTTP != "127.0.0.1:8080" || f.Server.Listen.GRPC != "127.0.0.1:9443" || f.Deployment.PublicURL != "http://127.0.0.1:8080" ||
		f.Gateway.PublicAddr != "127.0.0.1:9443" || f.Models.PublicURL != "http://127.0.0.1:8080/models" {
		t.Fatalf("the starter file's addresses: %+v", f)
	}
	if len(f.Sandbox.Providers) != 1 || f.Sandbox.Providers[0].Name != "local" || f.Sandbox.Providers[0].Kind != config.SandboxLocal || !f.Sandbox.Providers[0].Default {
		t.Fatalf("the starter file's instances: %+v", f.Sandbox.Providers)
	}
	for _, w := range warnings(f, path) {
		if strings.Contains(w, "loopback") {
			t.Errorf("the starter file warns about loopback: %q", w)
		}
	}
	if len(f.Models.Catalog) == 0 {
		t.Fatal("missing starter facts")
	}
	for _, m := range f.Models.Catalog {
		if m.Provider != "" {
			t.Fatal("starter offers a model")
		}
	}
	if len(f.Models.Providers) != 0 {
		t.Fatalf("the starter file has a model provider: %+v", f.Models.Providers)
	}
	if created, err := EnsureConfig(path); err != nil || created {
		t.Fatalf("a second EnsureConfig = %v, %v", created, err)
	}
	if again, _ := os.ReadFile(path); string(again) != string(b) {
		t.Fatal("an existing file was rewritten")
	}
}

func TestWarnings(t *testing.T) {
	dir := t.TempDir()
	tf := newTestFile(t, "127.0.0.1:8080", "127.0.0.1:9443", "postgres://x")
	tf.section("models")["public_url"] = "https://models.example.com"
	delete(tf.section("models"), "catalog")
	delete(tf.section("models"), "providers")
	path := tf.write(t, dir)
	got := warnings(loadTestFile(t, path), path)
	if len(got) != 1 || !strings.Contains(got[0], "models.providers in "+path) || !strings.Contains(got[0], "paddock server restart") ||
		!strings.Contains(got[0], "paddock model-providers create") {
		t.Errorf("warnings = %q", got)
	}
	tf.section("models")["providers"] = []any{map[string]any{"name": "anthropic", "protocols": []any{"anthropic"}, "api_key": "k"}}
	tf.section("models")["catalog"] = map[string]any{"m": map[string]any{"provider": "anthropic"}}
	tf.section("gateway")["public_addr"] = "127.0.0.1:9443"
	path = tf.write(t, dir)
	got = warnings(loadTestFile(t, path), path)
	if len(got) != 0 {
		t.Errorf("warnings with only the local instance = %q", got)
	}
	tf.section("sandbox")["providers"] = append(tf.section("sandbox")["providers"].([]any), map[string]any{"name": "box", "kind": "e2b", "api_key": "k", "image": "tmpl"})
	tf["runtime"] = map[string]any{"daemon_releases_url": "https://releases.example.com/paddockd"}
	path = tf.write(t, dir)
	got = warnings(loadTestFile(t, path), path)
	if len(got) != 1 || got[0] != "gateway.public_addr is a loopback address, 127.0.0.1:9443, so sandboxes of the remote instance box cannot reach the deployment" {
		t.Errorf("warnings with a remote instance = %q", got)
	}
}

func TestConfigChangedComparesTheStartedFile(t *testing.T) {
	home, err := ResolveHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(t.TempDir(), config.FileName)
	if err := os.WriteFile(started, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := state{Config: started, ConfigSHA256: fileHash(started)}
	if err := os.WriteFile(home.ConfigFile(), []byte("other: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st.configChanged() {
		t.Fatal("another file of the home counts as a change of the started file")
	}
	if err := os.WriteFile(started, []byte("a: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !st.configChanged() {
		t.Fatal("a change of the started file is not reported")
	}
}
