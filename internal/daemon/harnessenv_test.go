// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestHarnessEnvironKeepsOnlyTheWhitelist(t *testing.T) {
	in := []string{
		"HOME=/home/user", "USER=user", "LOGNAME=user", "PATH=/usr/bin", "SHELL=/bin/bash", "LANG=C.UTF-8",
		"LC_ALL=C.UTF-8", "TZ=UTC", "TMPDIR=/tmp",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "NODE_EXTRA_CA_CERTS=/ca.crt", "REQUESTS_CA_BUNDLE=/ca.crt",
		"PADDOCK_AGENT_ID=agt_1", "PADDOCK_GATEWAY_ADDR=gw:443", "PADDOCK_LOG_LEVEL=debug",
		"PADDOCK_ROOT=/tmp/root", "PADDOCK_TOOL_ADDR=127.0.0.1:7781", "PADDOCK_START=START_FIRST_BOOT",
		"ANTHROPIC_API_KEY=sk-1", "GIT_CONFIG_COUNT=1", "AWS_SECRET_ACCESS_KEY=x", "LD_PRELOAD=/evil.so",
	}
	got := harnessEnviron(in)
	want := in[:12]
	if !slices.Equal(got, want) {
		t.Fatalf("harnessEnviron = %q, want %q", got, want)
	}
}

func TestRestrictEnvDropsDaemonVariables(t *testing.T) {
	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range saved {
			k, v, _ := strings.Cut(kv, "=")
			os.Setenv(k, v)
		}
	})
	t.Setenv("PADDOCK_AGENT_ID", "agt_1")
	t.Setenv("PADDOCK_GATEWAY_ADDR", "gw:443")
	t.Setenv("SSL_CERT_FILE", "/ca.crt")
	t.Setenv("PATH", "/usr/bin")
	if err := RestrictEnv(); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"PADDOCK_AGENT_ID": "", "PADDOCK_GATEWAY_ADDR": "", "SSL_CERT_FILE": "/ca.crt", "PATH": "/usr/bin"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q after RestrictEnv, want %q", k, got, want)
		}
	}
}
