// SPDX-License-Identifier: AGPL-3.0-only

package signedtoken

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func seed(b byte) string {
	s := make([]byte, ed25519.SeedSize)
	for i := range s {
		s[i] = b + byte(i)
	}
	return base64.StdEncoding.EncodeToString(s)
}

func mustKeys(t *testing.T, list ...string) Keys {
	t.Helper()
	k, err := ParseKeys(list...)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pubOf(t *testing.T, seedB64 string) string {
	t.Helper()
	return strings.TrimSpace(mustKeys(t, seedB64).PublicKeys())
}

func kidOf(t *testing.T, seedB64 string) string {
	t.Helper()
	pub, err := base64.StdEncoding.DecodeString(pubOf(t, seedB64))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pub)
	return b64.EncodeToString(sum[:8])
}

var now = time.Unix(1763000000, 0)

func parts(t *testing.T, token string) []string {
	t.Helper()
	rest, ok := strings.CutPrefix(token, Prefix)
	if !ok {
		t.Fatalf("token %q lacks the prefix", token)
	}
	return strings.Split(rest, ".")
}

func agentClaims() Claims {
	name := "ada"
	return Claims{Audience: AudienceAPI, Subject: "prj_1", Project: "prj_1", IssuedAt: now.Unix(), ExpiresAt: now.Unix() + 60,
		TokenID: "tok_1", Agents: []string{"agt_1"}, Session: "ses_1", Author: Author{ID: "usr_1", Name: &name}, Grants: []string{"sessions:send", "usage:read"}}
}

func TestMachineCredentialRoundTrip(t *testing.T) {
	k := mustKeys(t, seed(1))
	token, err := k.Issue(AudienceGateway, "agt_a", "prj_a", now, now.Add(Lifetime(AudienceGateway)))
	if err != nil {
		t.Fatal(err)
	}
	p := parts(t, token)
	h, _ := b64.DecodeString(p[0])
	var hdr map[string]string
	if err := json.Unmarshal(h, &hdr); err != nil || !reflect.DeepEqual(hdr, map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": kidOf(t, seed(1))}) {
		t.Fatalf("header = %s", h)
	}
	sig, _ := b64.DecodeString(p[2])
	if !ed25519.Verify(k.Verifier[0], []byte(p[0]+"."+p[1]), sig) {
		t.Fatal("the signature is not Ed25519 over header.payload")
	}
	payload, _ := b64.DecodeString(p[1])
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["aud"] != "gateway" || raw["sub"] != "agt_a" || raw["prj"] != "prj_a" || raw["iat"] != float64(now.Unix()) ||
		raw["exp"] != float64(now.Add(time.Hour).Unix()) || len(raw) != 5 {
		t.Fatalf("payload = %s", payload)
	}
	c, err := k.Verify(token, AudienceGateway, now.Add(time.Hour-time.Second))
	if err != nil || c.Subject != "agt_a" || c.Project != "prj_a" {
		t.Fatalf("Verify = %+v, %v", c, err)
	}
}

func TestAgentTokenRoundTrip(t *testing.T) {
	k := mustKeys(t, seed(1))
	c := agentClaims()
	token, err := k.Sign(c)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := b64.DecodeString(parts(t, token)[1])
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{"aud", "sub", "prj", "iat", "exp", "jti", "agt", "ses", "aut", "g"} {
		if _, ok := raw[claim]; !ok {
			t.Fatalf("payload %s lacks %s", payload, claim)
		}
	}
	if !reflect.DeepEqual(raw["g"], []any{"sessions:send", "usage:read"}) {
		t.Fatalf("g = %v, want the names of the grants", raw["g"])
	}
	got, err := k.Verify(token, AudienceAPI, now)
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("Verify = %+v, %v", got, err)
	}
	if _, err := k.Verify(token, AudienceAPI, now.Add(time.Minute)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	for name, change := range map[string]func(*Claims){
		"narrowed with terminal":     func(c *Claims) { c.Grants = append(c.Grants, "terminal") },
		"narrowed with files:read":   func(c *Claims) { c.Grants = append(c.Grants, "files:read") },
		"narrowed with files:write":  func(c *Claims) { c.Grants = append(c.Grants, "files:write") },
		"a grant that is none":       func(c *Claims) { c.Grants = append(c.Grants, "s") },
		"narrowed without its agent": func(c *Claims) { c.Agents = nil },
		"over 100 agents":            func(c *Claims) { c.Session, c.Agents = "", make([]string, MaxAgents+1) },
		"no jti":                     func(c *Claims) { c.TokenID = "" },
		"no author":                  func(c *Claims) { c.Author = Author{} },
		"no project":                 func(c *Claims) { c.Project = "" },
		"no exp":                     func(c *Claims) { c.ExpiresAt = 0 },
	} {
		c := agentClaims()
		change(&c)
		bad, _ := k.Sign(c)
		if _, err := k.Verify(bad, AudienceAPI, now); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", name, err)
		}
	}
	wide := agentClaims()
	wide.Session, wide.Grants = "", append(wide.Grants, "files:read", "files:write", "terminal")
	tok, _ := k.Sign(wide)
	if _, err := k.Verify(tok, AudienceAPI, now); err != nil {
		t.Fatalf("an agent-wide token with files and terminal: %v", err)
	}
}

func TestLifetime(t *testing.T) {
	for aud, want := range map[string]time.Duration{
		AudienceModels: 24 * time.Hour, AudienceGateway: time.Hour, AudienceSandbox: time.Hour, AudienceAPI: 0,
	} {
		if got := Lifetime(aud); got != want {
			t.Errorf("Lifetime(%s) = %v, want %v", aud, got, want)
		}
	}
	k := mustKeys(t, seed(1))
	token, _ := k.Issue(AudienceModels, "agt_a", "prj_a", now, now.Add(Lifetime(AudienceModels)))
	if _, err := k.Verify(token, AudienceModels, now.Add(24*time.Hour-time.Second)); err != nil {
		t.Fatalf("a model credential before 24 h: %v", err)
	}
	if _, err := k.Verify(token, AudienceModels, now.Add(24*time.Hour)); !errors.Is(err, ErrExpired) {
		t.Fatalf("a model credential at 24 h: %v", err)
	}
}

func TestEachVerifierAcceptsOnlyItsIssuerAndAudience(t *testing.T) {
	api, runtime := mustKeys(t, seed(1)), mustKeys(t, seed(2))
	runtimePubs, err := ParsePublicKeys(strings.Fields(runtime.PublicKeys())...)
	if err != nil {
		t.Fatal(err)
	}
	agentToken, _ := api.Sign(agentClaims())
	machine := map[string]string{}
	forged := map[string]string{}
	for _, aud := range []string{AudienceGateway, AudienceModels, AudienceSandbox} {
		machine[aud], _ = runtime.Issue(aud, "agt_1", "prj_1", now, now.Add(Lifetime(aud)))
		forged[aud], _ = api.Issue(aud, "agt_1", "prj_1", now, now.Add(Lifetime(aud)))
	}
	c := agentClaims()
	c.Audience = AudienceAPI
	runtimeAgentToken, _ := runtime.Sign(c)

	for _, aud := range []string{AudienceGateway, AudienceModels, AudienceSandbox} {
		if _, err := runtimePubs.Verify(machine[aud], aud, now); err != nil {
			t.Errorf("%s: its own credential: %v", aud, err)
		}
		if _, err := runtimePubs.Verify(forged[aud], aud, now); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: a credential the api signed: %v", aud, err)
		}
		if _, err := runtimePubs.Verify(agentToken, aud, now); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: an agent token: %v", aud, err)
		}
		for _, other := range []string{AudienceGateway, AudienceModels, AudienceSandbox} {
			if other == aud {
				continue
			}
			if _, err := runtimePubs.Verify(machine[other], aud, now); !errors.Is(err, ErrAudience) {
				t.Errorf("%s: the %s credential: %v", aud, other, err)
			}
		}
		if _, err := api.Verify(machine[aud], AudienceAPI, now); !errors.Is(err, ErrBadSignature) {
			t.Errorf("api: the %s credential: %v", aud, err)
		}
		if _, err := api.Verify(forged[aud], AudienceAPI, now); !errors.Is(err, ErrAudience) {
			t.Errorf("api: an api-signed %s credential: %v", aud, err)
		}
	}
	if _, err := runtimePubs.Verify(runtimeAgentToken, AudienceGateway, now); !errors.Is(err, ErrAudience) {
		t.Errorf("gateway: a runtime-signed agent token: %v", err)
	}
	if _, err := api.Verify(runtimeAgentToken, AudienceAPI, now); !errors.Is(err, ErrBadSignature) {
		t.Errorf("api: a runtime-signed agent token: %v", err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	k := mustKeys(t, seed(1))
	token, _ := k.Issue(AudienceGateway, "agt_a", "prj_a", now, now.Add(time.Hour))
	p := parts(t, token)
	enc := func(s string) string { return b64.EncodeToString([]byte(s)) }
	resign := func(header, payload string) string {
		return Prefix + header + "." + payload + "." + b64.EncodeToString(ed25519.Sign(k.sign, []byte(header+"."+payload)))
	}
	noSub, _ := k.Sign(Claims{Audience: AudienceGateway, IssuedAt: now.Unix(), ExpiresAt: now.Unix() + 60})
	cases := []struct {
		name, token string
		want        error
	}{
		{"empty", "", ErrMalformed},
		{"no prefix", strings.TrimPrefix(token, Prefix), ErrMalformed},
		{"pdk_st_", "pdk_st_" + strings.TrimPrefix(token, Prefix), ErrMalformed},
		{"two parts", Prefix + p[0] + "." + p[1], ErrMalformed},
		{"bad base64", Prefix + p[0] + "." + p[1] + ".!!", ErrMalformed},
		{"no kid", resign(enc(`{"alg":"EdDSA","typ":"JWT"}`), p[1]), ErrMalformed},
		{"unknown kid", resign(enc(`{"alg":"EdDSA","typ":"JWT","kid":"AAAAAAAAAAA"}`), p[1]), ErrBadSignature},
		{"alg none", resign(enc(`{"alg":"none","kid":"`+kidOf(t, seed(1))+`"}`), p[1]), ErrBadSignature},
		{"altered", Prefix + p[0] + "." + enc(`{"aud":"gateway","sub":"agt_b","iat":1,"exp":9999999999}`) + "." + p[2], ErrBadSignature},
		{"no subject", noSub, ErrMalformed},
		{"audience a list", resign(p[0], enc(`{"aud":["gateway"],"sub":"agt_a","exp":9999999999}`)), ErrMalformed},
	}
	for _, c := range cases {
		if _, err := k.Verify(c.token, AudienceGateway, now); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := k.Verify(token, AudienceGateway, now.Add(time.Hour)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired: err = %v", err)
	}
	if _, err := (Verifier{}).Verify(token, AudienceGateway, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("no keys: %v", err)
	}
	if _, err := (Keys{}).Sign(agentClaims()); err == nil {
		t.Fatal("signing without keys succeeded")
	}
}

func TestAClientTokenCoversOnlyItsAgents(t *testing.T) {
	k := mustKeys(t, seed(1))
	none := agentClaims()
	none.Agents, none.Session = nil, ""
	tok, err := k.Sign(none)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Verify(tok, AudienceAPI, now); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a token of no agent and no session: %v", err)
	}
	c := agentClaims()
	if !c.Covers(c.Project, c.Agents[0]) || c.Covers(c.Project, "agt_other") || none.Covers(none.Project, "agt_other") {
		t.Fatalf("Covers %+v", c)
	}
}

func TestNoExpiry(t *testing.T) {
	k := mustKeys(t, seed(1))
	if _, err := k.Issue(AudienceModels, "agt_a", "prj_a", now, time.Time{}); err == nil {
		t.Fatal("issued a credential without an expiry")
	}
	for _, aud := range []string{AudienceModels, AudienceGateway, AudienceSandbox} {
		token, _ := k.Sign(Claims{Audience: aud, Subject: "agt_a", Project: "prj_a", IssuedAt: now.Unix()})
		payload, _ := b64.DecodeString(parts(t, token)[1])
		if strings.Contains(string(payload), "exp") {
			t.Fatalf("payload = %s", payload)
		}
		if _, err := k.Verify(token, aud, now); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%s without an expiry: err = %v", aud, err)
		}
	}
}

func TestRotation(t *testing.T) {
	old := mustKeys(t, seed(1))
	token, _ := old.Issue(AudienceGateway, "agt_a", "", now, now.Add(time.Hour))
	rotated := mustKeys(t, seed(2), pubOf(t, seed(1)))
	if _, err := rotated.Verify(token, AudienceGateway, now); err != nil {
		t.Fatalf("a token of the previous key: %v", err)
	}
	fresh, _ := rotated.Issue(AudienceGateway, "agt_a", "", now, now.Add(time.Hour))
	h, _ := b64.DecodeString(parts(t, fresh)[0])
	if !strings.Contains(string(h), kidOf(t, seed(2))) {
		t.Fatalf("signed with an older key: %s", h)
	}
	if _, err := old.Verify(fresh, AudienceGateway, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("the new key's token on the old keys: %v", err)
	}
	if _, err := mustKeys(t, seed(2)).Verify(token, AudienceGateway, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("a token of a removed key: %v", err)
	}
	for _, list := range [][]string{strings.Fields(rotated.PublicKeys()), {pubOf(t, seed(2)), pubOf(t, seed(1))}} {
		pubs, err := ParsePublicKeys(list...)
		if err != nil {
			t.Fatal(err)
		}
		for _, tok := range []string{token, fresh} {
			if _, err := pubs.Verify(tok, AudienceGateway, now); err != nil {
				t.Fatalf("public keys %q: %v", list, err)
			}
		}
	}
	if _, err := ParseKeys(seed(1), pubOf(t, seed(1))); err == nil {
		t.Fatal("a repeated key was accepted")
	}
	for _, bad := range [][]string{nil, {""}, {"not base64!"}, {base64.StdEncoding.EncodeToString(make([]byte, 31))}, {seed(1), "abc"}, {seed(1), ""}} {
		if _, err := ParseKeys(bad...); err == nil {
			t.Fatalf("ParseKeys(%q) = nil error", bad)
		}
	}
	for _, bad := range [][]string{nil, {""}, {" ", " "}, {seed(1), "abc"}, {base64.StdEncoding.EncodeToString(make([]byte, 64))}} {
		if _, err := ParsePublicKeys(bad...); err == nil {
			t.Fatalf("ParsePublicKeys(%q) = nil error", bad)
		}
	}
}

func TestNewKeys(t *testing.T) {
	enc, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParseKeys(enc)
	if err != nil {
		t.Fatalf("ParseKeys(NewKey()) = %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(enc)
	if !k.sign.Equal(ed25519.NewKeyFromSeed(raw)) {
		t.Fatal("the first key does not sign")
	}
	if !(Keys{}).Empty() || k.Empty() || !(Verifier{}).Empty() {
		t.Fatal("Empty is wrong")
	}
}

func TestVerifyIncoming(t *testing.T) {
	k := mustKeys(t, seed(1))
	token, _ := k.Issue(AudienceGateway, "agt_a", "prj_a", now, now.Add(time.Hour))
	in := func(v ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(v...))
	}
	if c, err := VerifyIncoming(in("authorization", "Bearer "+token), k.Verifier, AudienceGateway, now); err != nil || c.Subject != "agt_a" {
		t.Fatalf("VerifyIncoming = %+v, %v", c, err)
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		at   time.Time
		want string
	}{
		"missing": {context.Background(), now, "missing credential"},
		"basic":   {in("authorization", "Basic "+token), now, "invalid credential"},
		"expired": {in("authorization", "Bearer "+token), now.Add(time.Hour), "expired credential"},
	} {
		_, err := VerifyIncoming(tc.ctx, k.Verifier, AudienceGateway, tc.at)
		if s := status.Convert(err); s.Code() != codes.Unauthenticated || s.Message() != tc.want {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestAllows(t *testing.T) {
	names := []string{"sessions:send", "sessions:manage", "files:read", "files:write", "terminal", "usage:read"}
	for _, held := range names {
		c := Claims{Grants: []string{held}}
		for _, name := range append(names, "", "*") {
			if want := name == held || held == "sessions:manage" && name == "sessions:send"; c.Allows(name) != want {
				t.Errorf("a token with %s: Allows(%q) = %v", held, name, !want)
			}
		}
	}
}

func TestPublicKeyIsTheSigningKeys(t *testing.T) {
	seed, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	prev, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k := mustKeys(t, seed, pubOf(t, prev))
	if got, want := k.PublicKey(), pubOf(t, seed); got != want {
		t.Fatalf("PublicKey = %q, want %q", got, want)
	}
	if (Keys{}).PublicKey() != "" {
		t.Fatal("empty Keys has a public key")
	}
}
