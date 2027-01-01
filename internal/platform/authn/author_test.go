// SPDX-License-Identifier: AGPL-3.0-only

package authn

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

func TestAuthor(t *testing.T) {
	long := strings.Repeat("x", MaxActorBytes+1)
	for _, c := range []struct {
		name   string
		values []string
		want   string
	}{
		{"none", nil, "nobody"},
		{"an id", []string{`{"id":"usr_1"}`}, "user usr_1"},
		{"a name", []string{`{"id":"usr_1","name":"Mei"}`}, "user usr_1 Mei"},
		{"two headers", []string{`{"id":"usr_1"}`, `{"id":"usr_2"}`}, "refused"},
		{"two objects", []string{`{"id":"usr_1"}{"id":"usr_2"}`}, "refused"},
		{"no object", []string{`usr_1`}, "refused"},
		{"a field that nobody knows", []string{`{"id":"usr_1","role":"admin"}`}, "refused"},
		{"no id", []string{`{"name":"Mei"}`}, "refused"},
		{"an empty id", []string{`{"id":""}`}, "refused"},
		{"a long id", []string{`{"id":"` + long + `"}`}, "refused"},
		{"a long name", []string{`{"id":"usr_1","name":"` + long + `"}`}, "refused"},
	} {
		h := http.Header{}
		for _, v := range c.values {
			h.Add(AuthorHeader, v)
		}
		a, err := Author(h)
		got := "nobody"
		var refused *apierror.Error
		switch {
		case errors.As(err, &refused) && refused.Status == http.StatusBadRequest && a == nil:
			got = "refused"
		case err != nil:
			got = err.Error()
		case a != nil:
			got = strings.TrimSpace(a.Kind + " " + a.GetId() + " " + a.GetName())
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
