// SPDX-License-Identifier: AGPL-3.0-only

package clicreds

import "testing"

func TestFor(t *testing.T) {
	for _, c := range []struct {
		creds                   Credentials
		base                    string
		wantKey, wantBU, wantPj string
	}{
		{Credentials{}, "", "", "", ""},
		{Credentials{Credential: "k", BaseURL: "http://a.test", Project: "prj_1"}, "", "k", "http://a.test", "prj_1"},
		{Credentials{Credential: "k", BaseURL: "http://a.test", Project: "prj_1"}, "http://a.test/", "k", "http://a.test", "prj_1"},
		{Credentials{Credential: "k", BaseURL: "http://a.test", Project: "prj_1"}, "http://b.test", "", "", ""},
		{Credentials{Credential: "k"}, "", "", "", ""},
		{Credentials{BaseURL: "http://a.test"}, "", "", "http://a.test", ""},
		{Credentials{Project: "prj_1"}, "", "", "", ""},
	} {
		if k, b, p := c.creds.For(c.base); k != c.wantKey || b != c.wantBU || p != c.wantPj {
			t.Errorf("%+v.For(%q) = %q, %q, %q", c.creds, c.base, k, b, p)
		}
	}
}
