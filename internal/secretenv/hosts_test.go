// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import "testing"

func TestHeaderValue(t *testing.T) {
	for _, c := range []struct {
		h          SecretHost
		name, want string
	}{
		{SecretHost{Host: "a.example.com"}, "Authorization", "Bearer tok"},
		{SecretHost{Host: "a.example.com", Auth: AuthBasic, Username: "x-access-token"}, "Authorization", "Basic eC1hY2Nlc3MtdG9rZW46dG9r"},
		{SecretHost{Host: "a.example.com", Header: "X-Api-Key"}, "X-Api-Key", "tok"},
		{SecretHost{Host: "a.example.com", Header: "authorization"}, "authorization", "Bearer tok"},
		{SecretHost{Host: "a.example.com", Header: "X-Token", Auth: AuthBearer}, "X-Token", "Bearer tok"},
		{SecretHost{Host: "a.example.com", Auth: AuthRaw}, "Authorization", "tok"},
	} {
		if c.h.HeaderName() != c.name || c.h.HeaderValue("tok") != c.want {
			t.Errorf("%+v: %s: %s", c.h, c.h.HeaderName(), c.h.HeaderValue("tok"))
		}
	}
}
