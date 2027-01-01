// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
)

func TestServerArgsSendTheSessionHeader(t *testing.T) {
	l := adaptercore.Launch{Launch: adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Session: "ses_1"}}}
	got := strings.Join(args(l), " ")
	if !strings.Contains(got, `base_url="http://models.local/v1",`) || !strings.Contains(got, `wire_api="responses",http_headers={"Paddock-Session"="ses_1"}}`) {
		t.Fatalf("args %s", got)
	}
}
