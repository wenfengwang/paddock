// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func TestEndpointEnvSendsTheSessionHeader(t *testing.T) {
	to := func(e adapter.ModelEndpoint) adaptercore.Launch {
		return adaptercore.Launch{Launch: adapter.Launch{Model: &e}}
	}
	if h := fixed(to(adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t", Session: "ses_1"}))[headersKey]; h != "Paddock-Session: ses_1" {
		t.Fatalf("%s = %q", headersKey, h)
	}
	if h := fixed(to(adapter.ModelEndpoint{BaseURL: "http://models.local"}))[headersKey]; h != "" {
		t.Fatalf("a header %q without a session", h)
	}
	if Refuse(to(adapter.ModelEndpoint{}), &corev1.Config{Env: map[string]string{headersKey: "x"}})["env"] == nil {
		t.Fatal("the session header is not reserved")
	}
}
