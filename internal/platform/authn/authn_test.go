// SPDX-License-Identifier: AGPL-3.0-only

package authn

import (
	"encoding/base64"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func reason(err error) string {
	var e *apierror.Error
	if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
		return e.Reason
	}
	return ""
}

func TestCredential(t *testing.T) {
	cases := []struct {
		header string
		token  string
		reason string
	}{
		{"Bearer secret-of-a-deployment", "secret-of-a-deployment", ""},
		{"Bearer pdk_at_x.y.z", "pdk_at_x.y.z", ""},
		{"bearer pdk_at_x.y.z", "pdk_at_x.y.z", ""},
		{"Bearer  sk-other ", "sk-other", ""},
		{"Bearer pdk_sk_old", "pdk_sk_old", ""},
		{"Bearer eyJ.eyJ.sig", "eyJ.eyJ.sig", ""},
		{"", "", "missing"},
		{"Bearer ", "", "malformed"},
		{"Basic abc", "", "malformed"},
	}
	for _, c := range cases {
		token, err := Credential(http.Header{"Authorization": {c.header}})
		if reason(err) != c.reason || token != c.token {
			t.Fatalf("Credential(%q) = %q, %v; want %q, reason %q", c.header, token, err, c.token, c.reason)
		}
	}
}

func TestClientToken(t *testing.T) {
	api, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	runtime, _ := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(append(make([]byte, 31), 1)))
	now := time.Unix(1_800_000_000, 0)
	c := signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: "agt_1", Project: "prj_1", IssuedAt: now.Unix(), ExpiresAt: now.Unix() + 60,
		TokenID: "tok_1", Author: signedtoken.Author{ID: "usr_1"}, Agents: []string{"agt_1"}}
	tok, _ := api.Sign(c)
	if got, err := ClientToken(api.Verifier, tok, now); err != nil || got.Subject != "agt_1" {
		t.Fatalf("ClientToken = %+v, %v", got, err)
	}
	gateway, _ := api.Issue(signedtoken.AudienceGateway, "agt_1", "prj_1", now, now.Add(time.Hour))
	machine, _ := runtime.Issue(signedtoken.AudienceGateway, "agt_1", "prj_1", now, now.Add(time.Hour))
	forged, _ := runtime.Sign(c)
	for _, tc := range []struct {
		name, token, reason string
		at                  time.Time
	}{
		{"expired", tok, "expired", now.Add(time.Minute)},
		{"another issuer's agent token", forged, "malformed", now},
		{"a machine credential", machine, "malformed", now},
		{"another audience", gateway, "malformed", now},
		{"garbage", signedtoken.Prefix + "x", "malformed", now},
	} {
		if _, err := ClientToken(api.Verifier, tc.token, tc.at); reason(err) != tc.reason {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.reason)
		}
	}
}
