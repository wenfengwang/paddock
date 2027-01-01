// SPDX-License-Identifier: AGPL-3.0-only

package signedtoken

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/authz"
)

const Prefix = "pdk_at_"

const MaxAgents = 100

const (
	AudienceAPI     = "api"
	AudienceGateway = "gateway"
	AudienceModels  = "models"
	AudienceSandbox = "sandbox"
)

func Lifetime(audience string) time.Duration {
	switch audience {
	case AudienceModels:
		return 24 * time.Hour
	case AudienceGateway, AudienceSandbox:
		return time.Hour
	}
	return 0
}

type Claims struct {
	Audience  string   `json:"aud"`
	Subject   string   `json:"sub"`
	Project   string   `json:"prj,omitempty"`
	IssuedAt  int64    `json:"iat"`
	ExpiresAt int64    `json:"exp,omitempty"`
	TokenID   string   `json:"jti,omitempty"`
	Agents    []string `json:"agt,omitempty"`
	Session   string   `json:"ses,omitempty"`
	Author    Author   `json:"aut,omitzero"`
	Grants    []string `json:"g,omitempty"`
}

type Author struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

// A Grant is what a client token can allow. Whoever makes the token has to be
// allowed the action himself.
type Grant struct {
	Action    authz.Action
	AgentWide bool // not for a token narrowed to a session
}

var Grants = map[string]Grant{
	"sessions:send":   {Action: authz.AgentsSend},
	"sessions:manage": {Action: authz.AgentsSend},
	"files:read":      {Action: authz.AgentsFilesRead, AgentWide: true},
	"files:write":     {Action: authz.AgentsFilesWrite, AgentWide: true},
	"terminal":        {Action: authz.AgentsSandbox, AgentWide: true},
	"usage:read":      {Action: authz.UsageRead},
}

func (c *Claims) Covers(projectID, agentID string) bool {
	return c.Project == projectID && slices.Contains(c.Agents, agentID)
}

// Allows says whether a client token has a grant. Who may manage sessions may also send to them.
func (c *Claims) Allows(grant string) bool {
	return slices.Contains(c.Grants, grant) || grant == "sessions:send" && slices.Contains(c.Grants, "sessions:manage")
}

// client says whether the claims are whole for a client token.
func (c *Claims) client() bool {
	unfit := func(name string) bool {
		g, known := Grants[name]
		return !known || g.AgentWide && c.Session != ""
	}
	return c.TokenID != "" && c.Project != "" && c.Author.ID != "" && len(c.Agents) > 0 && len(c.Agents) <= MaxAgents &&
		(c.Session == "" || len(c.Agents) == 1) && !slices.ContainsFunc(c.Grants, unfit)
}

var (
	ErrMalformed    = errors.New("malformed token")
	ErrBadSignature = errors.New("token signature does not verify")
	ErrAudience     = errors.New("token is for another audience")
	ErrExpired      = errors.New("expired token")
)

var b64 = base64.RawURLEncoding

func (k Keys) Sign(c Claims) (string, error) {
	if k.Empty() {
		return "", errors.New("sign token: no key")
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode token: %w", err)
	}
	header := fmt.Sprintf(`{"alg":"EdDSA","typ":"JWT","kid":%q}`, keyID(k.Verifier[0]))
	signed := b64.EncodeToString([]byte(header)) + "." + b64.EncodeToString(payload)
	return Prefix + signed + "." + b64.EncodeToString(ed25519.Sign(k.sign, []byte(signed))), nil
}

func (k Keys) Issue(audience, subject, project string, now, expires time.Time) (string, error) {
	if expires.IsZero() {
		return "", errors.New("issue token: no expiry")
	}
	c := Claims{Audience: audience, Subject: subject, Project: project, IssuedAt: now.Unix(), ExpiresAt: expires.Unix()}
	return k.Sign(c)
}

func (v Verifier) Verify(token, audience string, now time.Time) (Claims, error) {
	rest, ok := strings.CutPrefix(token, Prefix)
	parts := strings.Split(rest, ".")
	if !ok || len(parts) != 3 {
		return Claims{}, ErrMalformed
	}
	var header struct{ Alg, Kid string }
	signature, err := b64.DecodeString(parts[2])
	if err != nil || decode(parts[0], &header) != nil || header.Kid == "" {
		return Claims{}, ErrMalformed
	}
	i := slices.IndexFunc(v, func(pub ed25519.PublicKey) bool { return keyID(pub) == header.Kid })
	if header.Alg != "EdDSA" || i < 0 || !ed25519.Verify(v[i], []byte(parts[0]+"."+parts[1]), signature) {
		return Claims{}, ErrBadSignature
	}
	var c Claims
	switch {
	case decode(parts[1], &c) != nil || c.Subject == "" || c.ExpiresAt == 0:
		return Claims{}, ErrMalformed
	case c.Audience != audience:
		return Claims{}, ErrAudience
	case audience == AudienceAPI && !c.client():
		return Claims{}, ErrMalformed
	case now.Unix() >= c.ExpiresAt:
		return Claims{}, ErrExpired
	}
	return c, nil
}

func decode(part string, into any) error {
	raw, err := b64.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}
