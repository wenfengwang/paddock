// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/models/vendors/vendortest"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

func TestCheck(t *testing.T) {
	vendor := httptest.NewServer(vendortest.Vendor())
	defer vendor.Close()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			http.Error(w, `{"error":{"message":"no such route"}}`, http.StatusNotFound)
			return
		}
		vendortest.Vendor().ServeHTTP(w, r)
	}))
	defer old.Close()
	both := []string{vendors.OpenAI, vendors.Anthropic}
	m := config.Models{
		Providers: []config.ModelProvider{{Name: "gateway", Protocols: both, BaseURL: vendor.URL}, {Name: "spare", Protocols: both[:1], BaseURL: vendor.URL}},
		Catalog:   []config.Model{{ID: "one", Provider: "gateway"}, {ID: "two", Provider: "gateway"}, {ID: "three", Provider: "old"}},
	}
	for _, want := range [][]string{
		{"PROVIDER PROTOCOL MODEL RESULT", "gateway openai one ok", "gateway anthropic one ok", "spare - - not checked: models.catalog binds no model to it"},
		{"old openai three ok", "old anthropic three tool call: the provider answered 404: no such route"},
	} {
		var out strings.Builder
		err := Check(t.Context(), m, &out)
		if fails := len(m.Providers) == 3; (err != nil) != fails {
			t.Errorf("err = %v, want one: %v", err, fails)
		}
		var lines []string
		for line := range strings.Lines(out.String()) {
			lines = append(lines, strings.Join(strings.Fields(line), " "))
		}
		if got := strings.Join(lines, "\n"); !strings.Contains(got, strings.Join(want, "\n")) {
			t.Errorf("said\n%s\nwant\n%s", got, strings.Join(want, "\n"))
		}
		m.Providers = append(m.Providers, config.ModelProvider{Name: "old", Protocols: both, BaseURL: old.URL})
	}
}
