// SPDX-License-Identifier: AGPL-3.0-only

package sandbox_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func TestFilesHoldEachSecretAsItsMarkSays(t *testing.T) {
	home := t.TempDir()
	p, err := local.New(local.Config{Home: home, Daemon: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: local.Image, Key: "k", Metadata: map[string]string{"paddock_agent_id": "agt_marks"}})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(local.AgentsDir(home), "agt_marks")
	creds := filepath.Join(root, sandboxlayout.CredentialsDir)
	if err := os.MkdirAll(creds, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"gateway", "old"} {
		if err := os.WriteFile(filepath.Join(creds, stale), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err = sandboxtest.Write(ctx, p, id, sandbox.Files{Keys: "k", Secrets: sandbox.Secrets{
		Credentials: []sandbox.Credential{
			{Audience: "gateway", Host: "gateway.test", Token: "token-g", Injected: true},
			{Audience: "models", Host: "models.test", Token: "token-m"},
		},
		Bound: []sandbox.BoundSecret{
			{Name: "MIXED", Value: "mixed-value", Headers: []sandbox.BoundHeader{
				{Host: "a.test", Header: "Authorization", Auth: "bearer", HeaderValue: "Bearer mixed-value", Injected: true},
				{Host: "b.test", Header: "X-Key", Auth: "raw", HeaderValue: "mixed-value"},
			}},
			{Name: "INJECTED", Value: "injected-value", Headers: []sandbox.BoundHeader{
				{Host: "c.test", Header: "Authorization", Auth: "basic", Username: "u", HeaderValue: "Basic x", Injected: true},
			}},
			{Name: "PLAIN", Value: "plain-value"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(creds, "models")); err != nil || string(b) != "token-m" {
		t.Fatalf("the models credential's file = %q, %v", b, err)
	}
	if fi, _ := os.Stat(filepath.Join(creds, "models")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("the models credential's mode %v", fi.Mode())
	}
	for _, gone := range []string{"gateway", "old"} {
		if _, err := os.Stat(filepath.Join(creds, gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the %s credential's file is left: %v", gone, err)
		}
	}
	path := secretenv.Path(root)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.json %v, %v", fi, err)
	}
	got, err := secretenv.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Credentials) != 2 || got.InFile("gateway") || !got.InFile("models") || got.Credentials[1].Host != "models.test" {
		t.Fatalf("credentials %+v", got.Credentials)
	}
	vars := got.Vars()
	if vars["MIXED"] != "mixed-value" {
		t.Fatalf("a secret with one header not injected holds %q, want its value", vars["MIXED"])
	}
	if vars["INJECTED"] != secretenv.Placeholder("INJECTED") {
		t.Fatalf("a secret with every header injected holds %q, want its placeholder", vars["INJECTED"])
	}
	if vars["PLAIN"] != "plain-value" {
		t.Fatalf("a plain secret holds %q, want its value", vars["PLAIN"])
	}
	if h := got.Secrets[0].Hosts; len(h) != 2 || !h[0].Injected || h[1].Injected || h[1].Header != "X-Key" || h[1].Auth != "raw" {
		t.Fatalf("the mixed secret's hosts %+v", h)
	}
	if h := got.Secrets[1].Hosts[0]; h.Username != "u" || h.Auth != "basic" {
		t.Fatalf("the injected secret's host %+v", h)
	}
	if err := sandboxtest.Write(ctx, p, id, sandbox.Files{Secrets: sandbox.Secrets{Credentials: []sandbox.Credential{{Audience: "../x", Token: "t"}}}}); err == nil {
		t.Fatal("an audience with a path was written")
	}

	upload, err := sandbox.Files{Keys: "new"}.Upload(ctx, p, id)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, sandboxlayout.ConfigDir)
	if err := os.Chmod(config, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(config, 0o700) })
	res, err := p.RunRoot(ctx, id, sandbox.Run(upload, "echo after"))
	if err != nil || res.ExitCode == 0 || res.Stdout != "" {
		t.Fatalf("a script that cannot write = %+v, %v; want it to fail, and nothing run after it", res, err)
	}
	if _, err := os.Stat(filepath.Join(root, upload)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the upload is left after a run that failed: %v", err)
	}
}

func TestAReaderSeesEachFileWhole(t *testing.T) {
	home := t.TempDir()
	p, err := local.New(local.Config{Home: home, Daemon: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: local.Image, Key: "k", Metadata: map[string]string{"paddock_agent_id": "agt_whole"}})
	if err != nil {
		t.Fatal(err)
	}
	contents := []string{strings.Repeat("o", 1<<20), strings.Repeat("n", 1<<20)}
	if err := sandboxtest.Write(ctx, p, id, sandbox.Files{Keys: contents[0]}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		var err error
		for i := 0; i < 20 && err == nil; i++ {
			err = sandboxtest.Write(ctx, p, id, sandbox.Files{Keys: contents[i%2]})
		}
		done <- err
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
			if b, err := os.ReadFile(filepath.Join(local.AgentsDir(home), "agt_whole", sandboxlayout.RuntimeKeys)); err != nil || !slices.Contains(contents, string(b)) {
				t.Fatalf("a reader found %d bytes, %v; want the old content or the new", len(b), err)
			}
		}
	}
}
