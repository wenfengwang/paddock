// SPDX-License-Identifier: AGPL-3.0-only

//go:build instabox

package instabox_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
)

func TestRealProviderContract(t *testing.T) {
	key, snapshot, releases := os.Getenv("INSTABOX_API_KEY"), os.Getenv("INSTABOX_SNAPSHOT"), os.Getenv("PADDOCK_DAEMON_RELEASES_URL")
	if key == "" || snapshot == "" || releases == "" {
		t.Skip("needs INSTABOX_API_KEY, INSTABOX_SNAPSHOT, a snapshot of the sandbox image (scripts/build-sandbox-image.sh --provider instabox), and PADDOCK_DAEMON_RELEASES_URL, where its paddockd is published")
	}
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		p := instabox.NewProvider(key, os.Getenv("INSTABOX_API_URL"), http.DefaultClient, daemonrelease.New(releases, http.DefaultClient))
		unreachable := instabox.NewProvider(key, "http://127.0.0.1:1", http.DefaultClient, p.Releases)
		return sandboxtest.Setup{Provider: p, Image: snapshot, Unreachable: unreachable, Inspect: sandboxtest.InspectRoot(p), RootOwner: "root"}
	})
}
