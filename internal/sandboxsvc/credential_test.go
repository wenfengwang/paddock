// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func TestCredentialCheck(t *testing.T) {
	keys, err := signedtoken.ParseKeys("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=")
	if err != nil {
		t.Fatal(err)
	}
	other, err := signedtoken.ParseKeys("ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "runtime-keys")
	now := time.Unix(1763000000, 0)
	check := CredentialCheck(file, "agt_a", func() time.Time { return now })
	good, _ := keys.Issue(signedtoken.AudienceSandbox, "agt_a", "", now, now.Add(time.Minute))
	if err := check(good); err == nil {
		t.Fatal("accepted with no keys file")
	}
	if err := os.WriteFile(file, []byte(keys.PublicKeys()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := check(good); err != nil {
		t.Fatalf("the runtime's credential: %v", err)
	}
	expired, _ := keys.Issue(signedtoken.AudienceSandbox, "agt_a", "", now.Add(-time.Hour), now)
	gateway, _ := keys.Issue(signedtoken.AudienceGateway, "agt_a", "", now, now.Add(time.Minute))
	otherAgent, _ := keys.Issue(signedtoken.AudienceSandbox, "agt_b", "", now, now.Add(time.Minute))
	unknownKey, _ := other.Issue(signedtoken.AudienceSandbox, "agt_a", "", now, now.Add(time.Minute))
	agentToken, _ := other.Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: "agt_a", Project: "prj_a", IssuedAt: now.Unix(),
		ExpiresAt: now.Add(time.Minute).Unix(), TokenID: "tok_1", Author: signedtoken.Author{ID: "usr_1"}, Grants: []string{"terminal"}})
	for name, c := range map[string]string{"expired": expired, "another audience": gateway, "another agent": otherAgent, "an unknown key": unknownKey,
		"an agent token": agentToken} {
		if err := check(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := check(expired); !errors.Is(err, signedtoken.ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	if err := os.WriteFile(file, []byte(other.PublicKeys()+keys.PublicKeys()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := check(unknownKey); err != nil {
		t.Fatalf("a key written at a later wake: %v", err)
	}
}
