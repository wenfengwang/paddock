// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/host/hosttest"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "paddock-gateway")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build the gateway: %v\n%s", err, out)
	}
	return bin
}

func writeFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "paddock-server.yaml")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheGatewayRefusesABadFile(t *testing.T) {
	bin := build(t)
	path := writeFile(t, "database: { url: postgres://db/paddock }\ngateway: { public_adr: \"g:443\" }\n")
	out, err := exec.Command(bin, "--config", path).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("the gateway exited with %v:\n%s", err, out)
	}
	for _, want := range []string{"deployment.public_url: required", "keys.runtime: required, or keys.runtime_public", "gateway.public_adr"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
}

func TestTheGatewayAnswersCORS(t *testing.T) {
	bin := build(t)
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	httpAddr := porttest.Addr(t)
	path := writeFile(t, fmt.Sprintf(`deployment: { public_url: "http://%s" }
database: { url: %q }
keys: { runtime_public: [%q] }
api: { internal_addr: "127.0.0.1:1" }
gateway: { listen: { http: %q, grpc: %q, daemon: %q } }
runtime: { internal_addr: "127.0.0.1:1" }
`, httpAddr, pgtest.URL(t), strings.TrimSpace(keys.PublicKeys()), httpAddr, porttest.Addr(t), porttest.Addr(t)))
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--config", path)
	var stderr bytes.Buffer
	cmd.Stdout = &stderr
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
		if t.Failed() {
			t.Logf("the gateway:\n%s", stderr.String())
		}
	})
	base := "http://" + httpAddr
	deadline := time.Now().Add(time.Minute)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && resp.Header.Get("X-Paddock-Service") == "gateway" {
				break
			}
			err = fmt.Errorf("/healthz: %s, service %q", resp.Status, resp.Header.Get("X-Paddock-Service"))
		}
		select {
		case <-exited:
			t.Fatalf("the gateway exited:\n%s", stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway does not listen: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	hosttest.CheckCORS(t, base+"/v1/agents/agt_x/sessions")
}
