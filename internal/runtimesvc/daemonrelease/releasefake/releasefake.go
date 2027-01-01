// SPDX-License-Identifier: AGPL-3.0-only

package releasefake

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const Version = "0.0.0-fake"

var Binary = []byte("#!/bin/sh\n# paddockd " + Version + "\n")

const Base = "http://releases.fake"

type transport struct{}

func (transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != daemonrelease.URL(Base, Version) {
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(Binary)), Request: r}, nil
}

func Client() *http.Client { return &http.Client{Transport: transport{}} }

func Releases() *daemonrelease.Releases {
	return daemonrelease.New(Base, Client())
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func Check(root string) (stdout, stderr string, code int) {
	dir := filepath.Join(root, sandboxlayout.BinDir)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return Version + "\n" + sum(Binary) + "\n", "", 0
	}
	v, err := os.Readlink(filepath.Join(dir, "current"))
	if err != nil {
		return "", err.Error(), 3
	}
	out := v + "\n"
	if b, err := os.ReadFile(filepath.Join(dir, v, "paddockd")); err == nil {
		out += sum(b) + "\n"
	}
	return out, "", 0
}

func CheckMissingRelease(t *testing.T, p sandbox.Provider, id, root, version string) {
	t.Helper()
	dir := filepath.Join(root, sandboxlayout.BinDir)
	if err := os.MkdirAll(filepath.Join(dir, version), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, version, "paddockd")
	if err := os.WriteFile(bin, []byte("installed"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(version, link); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Resume(t.Context(), id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Check(t.Context(), id); !strings.Contains(sandbox.Reason(err), "paddockd "+version+" is not published") {
		t.Fatalf("Check: %v, want it refused, and the reason to name %s", err, version)
	}
	if v, err := os.Readlink(link); err != nil || v != version {
		t.Fatalf("current = %q, %v; want %s", v, err, version)
	}
	if b, err := os.ReadFile(bin); err != nil || string(b) != "installed" {
		t.Fatalf("installed binary = %q, %v", b, err)
	}
}
