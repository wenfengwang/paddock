// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func TestWhatATokenNeeds(t *testing.T) {
	keys, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	whole := TokenRequest{ProjectID: "prj_1", AgentIDs: []string{"agt_1"}, Author: signedtoken.Author{ID: "usr_1"}, TTL: time.Hour}
	if _, c, err := Mint(keys, time.Now(), whole); err != nil || len(c.Agents) != 1 {
		t.Fatalf("Mint = %+v, %v", c, err)
	}
	for name, without := range map[string]func(r *TokenRequest){
		"no agent":                func(r *TokenRequest) { r.AgentIDs = nil },
		"an author without an id": func(r *TokenRequest) { r.Author.ID = "" },
		"a short ttl":             func(r *TokenRequest) { r.TTL = MinTokenTTL - time.Second },
		"a long ttl":              func(r *TokenRequest) { r.TTL = MaxTokenTTL + time.Second },
	} {
		r := whole
		without(&r)
		if _, _, err := Mint(keys, time.Now(), r); err == nil {
			t.Errorf("minted a token with %s", name)
		}
	}
}
