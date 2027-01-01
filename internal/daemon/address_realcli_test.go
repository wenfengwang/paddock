// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestAConversationGoesOnWhenTheDaemonsAddressChangesRealCLI(t *testing.T) {
	for _, h := range slices.Sorted(maps.Keys(realModels)) {
		t.Run(string(h), func(t *testing.T) {
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "config: {}\n"})
			e.addr = "127.0.0.1:0"
			tools := "session_send"
			if h == harnesses.Codex {
				tools = "mcp__paddock"
			}
			answered := func(question string) {
				t.Helper()
				if end := e.ask("ses_1", question); !strings.Contains(end, " completed") {
					t.Errorf("the turn of %q ended %q", question, end)
				}
				if body := stub.asked(question); !strings.Contains(body, tools) {
					t.Errorf("%q came without the daemon's tools:\n%s", question, body)
				}
			}
			restart := func(c *corev1.Config) {
				t.Helper()
				launches := e.launches()
				old, err := url.Parse(launches[len(launches)-1].ToolServer.URL)
				if err != nil {
					t.Fatal(err)
				}
				e.stop()
				e.gw.SetSessionSettings("ses_1", c)
				other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Errorf("another program got the harness's %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}))
				other.Listener.Close()
				if other.Listener, err = net.Listen("tcp", old.Host); err != nil {
					t.Fatal(err)
				}
				other.Start()
				t.Cleanup(other.Close)
				e.boot(linkv1.Start_START_REBOOT, "")
			}

			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.realSession("ses_1", h, "bypass")
			answered("The first question.")
			restart(&corev1.Config{Model: proto.String(realModels[h]), PermissionMode: proto.String("bypass")})
			answered("The second question.")
			// Native starts no turn without a model, and Codex's own default is not in the test's catalog.
			if h == harnesses.ClaudeCode || h == harnesses.Pi {
				restart(&corev1.Config{PermissionMode: proto.String("bypass")})
				answered("The third question.")
			}
		})
	}
}
