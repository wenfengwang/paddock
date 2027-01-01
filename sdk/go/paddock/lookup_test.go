// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLookupOrder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	file := filepath.Join(dir, "paddock", "client", "credentials")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"credential":"sk_file","baseUrl":"http://file.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	if _, err := NewClient(Options{}); err == nil || !strings.Contains(err.Error(), "PADDOCK_BASE_URL") {
		t.Fatalf("no base URL, and the CLI's credentials file is not read: %v", err)
	}
	t.Setenv("PADDOCK_CREDENTIAL", "sk_env")
	t.Setenv("PADDOCK_BASE_URL", "http://env.test")
	c, _ := NewClient(Options{})
	if c.t.credential != "sk_env" || c.t.baseURL != "http://env.test/v1" {
		t.Fatalf("env: %+v", c.t)
	}
	c, _ = NewClient(Options{Credential: "sk_opt", BaseURL: "http://opt.test"})
	if c.t.credential != "sk_opt" || c.t.baseURL != "http://opt.test/v1" {
		t.Fatalf("options: %+v", c.t)
	}
	for _, base := range []string{"http://opt.test/v1", "http://opt.test/v1/"} {
		if _, err := NewClient(Options{BaseURL: base}); err == nil || !strings.Contains(err.Error(), "ends in /v1") {
			t.Fatalf("%s: %v", base, err)
		}
	}
	for _, base := range []string{"opt.test", "/paddock", "//opt.test", "ftp://opt.test", "http://", "http://user:pw@opt.test", "http://opt.test?x=1", "http://opt.test/#top", "http://opt.test?", "http://opt.test/#", "http://@x", "http://x ", "http://x\t/y", "http://x\\y", "http://x/a b"} {
		if _, err := NewClient(Options{BaseURL: base}); err == nil || !strings.Contains(err.Error(), "not an absolute http or https URL") {
			t.Fatalf("%s: %v", base, err)
		}
	}
	c, err := NewClient(Options{BaseURL: "https://example.test/paddock/"})
	if err != nil || c.t.baseURL != "https://example.test/paddock/v1" {
		t.Fatalf("path prefix: %v %+v", err, c)
	}
}
