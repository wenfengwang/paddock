// SPDX-License-Identifier: AGPL-3.0-only

package instabox_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const release = "#!/bin/sh\necho released\n"

func TestCheckReinstallsAChangedPaddockd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/0.1.2/paddockd" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(release))
	}))
	t.Cleanup(srv.Close)
	fake := instaboxfake.New()
	t.Cleanup(fake.Close)
	p := fake.Provider()
	p.Releases = daemonrelease.New(srv.URL, srv.Client())
	ctx := context.Background()
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: "sn_img", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(fake.Root(id), sandboxlayout.BinDir)
	os.MkdirAll(filepath.Join(dir, "0.1.2"), 0o755)
	os.Symlink("0.1.2", filepath.Join(dir, "current"))
	bin := filepath.Join(dir, "0.1.2", "paddockd")
	for _, reboot := range []bool{false, true} {
		os.WriteFile(bin, []byte("#!/bin/sh\necho changed\n"), 0o755)
		if reboot {
			if err := p.Reboot(ctx, id); err != nil {
				t.Fatalf("Reboot: %v", err)
			}
		}
		if _, err := p.Resume(ctx, id); err != nil {
			t.Fatalf("Resume, after a reboot %v: %v", reboot, err)
		}
		if err := p.Check(ctx, id); err != nil {
			t.Fatalf("Check, after a reboot %v: %v", reboot, err)
		}
		got, _ := os.ReadFile(bin)
		fi, _ := os.Stat(bin)
		if string(got) != release || fi.Mode().Perm() != 0o755 {
			t.Fatalf("after a reboot %v: paddockd %q %v, want the release", reboot, got, fi.Mode())
		}
	}
	for _, e := range fake.Execs() {
		if e.User != "root" {
			t.Fatalf("ran %q as %s", e.Argv, e.User)
		}
	}
}

func TestCheckRejectsAnUnpublishedPaddockd(t *testing.T) {
	fake := instaboxfake.New()
	t.Cleanup(fake.Close)
	p := fake.Provider()
	id, err := p.Create(t.Context(), sandbox.CreateRequest{Image: "sn_img", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	releasefake.CheckMissingRelease(t, p, id, fake.Root(id), "0.2.4")
	for _, e := range fake.Execs() {
		if e.User != "root" {
			t.Fatalf("ran %q as %s", e.Argv, e.User)
		}
	}
}
