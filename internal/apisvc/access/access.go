// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func identity(ctx context.Context, plugin authz.Plugin, credential string) (authz.Identity, error) {
	id, err := plugin.Authenticate(ctx, credential)
	if errors.Is(err, authz.ErrUnauthenticated) {
		return id, apierror.Unauthenticated("")
	}
	if err == nil {
		err = authz.CheckIdentity(id)
	}
	if err != nil {
		return id, fmt.Errorf("%w: %w", apierror.AuthorizationUnavailable(), err)
	}
	return id, nil
}

const (
	DefaultTokenTTL = time.Hour
	MinTokenTTL     = time.Minute
	MaxTokenTTL     = 24 * time.Hour
)

type TokenRequest struct {
	ProjectID string
	AgentIDs  []string
	SessionID string
	Author    signedtoken.Author
	TTL       time.Duration
	Grants    []string
}

func Mint(keys signedtoken.Keys, now time.Time, r TokenRequest) (string, signedtoken.Claims, error) {
	switch {
	case r.TTL < MinTokenTTL || r.TTL > MaxTokenTTL:
		return "", signedtoken.Claims{}, apierror.Invalid("ttlSeconds", "want %d to %d seconds",
			int(MinTokenTTL.Seconds()), int(MaxTokenTTL.Seconds()))
	case r.Author.ID == "" || len(r.Author.ID) > authn.MaxActorBytes:
		return "", signedtoken.Claims{}, apierror.Invalid("author.id", "an id is 1 to %d bytes", authn.MaxActorBytes)
	case r.Author.Name != nil && len(*r.Author.Name) > authn.MaxActorBytes:
		return "", signedtoken.Claims{}, apierror.Invalid("author.name", "a name is at most %d bytes",
			authn.MaxActorBytes)
	case len(r.AgentIDs) == 0:
		return "", signedtoken.Claims{}, apierror.Invalid("agents", "a token covers at least one agent")
	}
	now = now.Truncate(time.Second)
	c := signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: r.ProjectID, Project: r.ProjectID,
		IssuedAt: now.Unix(), ExpiresAt: now.Add(r.TTL).Unix(), TokenID: ids.New("tok"), Agents: r.AgentIDs,
		Session: r.SessionID, Author: r.Author, Grants: r.Grants}
	tok, err := keys.Sign(c)
	if err != nil {
		return "", signedtoken.Claims{}, fmt.Errorf("access: sign agent token: %w", err)
	}
	return tok, c, nil
}
