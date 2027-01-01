// SPDX-License-Identifier: AGPL-3.0-only

package sandbox_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
)

func TestAnAnswerIsNotFoundRefusedOrWorthAnotherTry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.URL.Query().Get("status"))
		w.Header().Set("Again", r.URL.Query().Get("again"))
		w.WriteHeader(code)
		fmt.Fprint(w, "the vendor's words")
	}))
	defer srv.Close()
	h := sandbox.HTTP{Name: "vendor", Client: srv.Client(), Read: func(a *sandbox.Answer, header http.Header, _ []byte) { a.Again = header.Get("Again") == "true" }}
	for _, c := range []struct {
		status int
		again  bool
		want   string
		field  string
	}{
		{400, false, sandboxtest.Refused, ""}, {401, false, sandboxtest.Refused, "apiKey"}, {402, false, sandboxtest.Refused, ""}, {403, false, sandboxtest.Refused, "apiKey"}, {422, false, sandboxtest.Refused, ""},
		{404, false, sandboxtest.NotFound, ""}, {408, false, sandboxtest.Again, ""}, {409, false, sandboxtest.Again, ""}, {425, false, sandboxtest.Again, ""}, {429, false, sandboxtest.Again, ""},
		{302, false, sandboxtest.Again, ""}, {500, false, sandboxtest.Again, ""}, {503, false, sandboxtest.Again, ""},
		{401, true, sandboxtest.Again, ""}, {402, true, sandboxtest.Again, ""}, {404, true, sandboxtest.Again, ""},
	} {
		_, err := h.JSON(t.Context(), "look", http.MethodGet, fmt.Sprintf("%s/?status=%d&again=%v", srv.URL, c.status, c.again), nil, nil, nil)
		field := ""
		if r, ok := errors.AsType[*sandbox.Refused](err); ok {
			field = r.Field
			if reason := sandbox.Reason(err); !strings.Contains(reason, strconv.Itoa(c.status)) || strings.Contains(reason, "vendor's") {
				t.Errorf("the reason of %d = %q, want the status and not the vendor's words", c.status, reason)
			}
		}
		if got := sandboxtest.Sort(err); got != c.want || field != c.field {
			t.Errorf("%d, another try %v = %s %s (%v), want %s %s", c.status, c.again, got, field, err, c.want, c.field)
		}
		if err != nil && !strings.Contains(err.Error(), strconv.Itoa(c.status)+" the vendor's words") {
			t.Errorf("the log of %d = %v, want the status and the vendor's words", c.status, err)
		}
	}
}
