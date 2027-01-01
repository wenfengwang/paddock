// SPDX-License-Identifier: AGPL-3.0-only

package authn

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

const (
	AuthorHeader  = "Paddock-Author"
	MaxActorBytes = 200
)

func Credential(h http.Header) (string, error) {
	header := h.Get("Authorization")
	if header == "" {
		return "", apierror.Unauthenticated("missing")
	}
	credential := signedtoken.Bearer(header)
	if credential == "" {
		return "", apierror.Unauthenticated("malformed")
	}
	return credential, nil
}

func ClientToken(v signedtoken.Verifier, credential string, now time.Time) (*signedtoken.Claims, error) {
	c, err := v.Verify(credential, signedtoken.AudienceAPI, now)
	switch {
	case errors.Is(err, signedtoken.ErrExpired):
		return nil, apierror.Unauthenticated("expired")
	case err != nil:
		return nil, apierror.Unauthenticated("malformed")
	}
	return &c, nil
}

// Author is the user for whom an app writes, or nil.
func Author(h http.Header) (*corev1.Actor, error) {
	values := h.Values(AuthorHeader)
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > 1 {
		return nil, apierror.Invalid(AuthorHeader, "send the header once")
	}
	var a struct{ ID, Name *string }
	d := json.NewDecoder(strings.NewReader(values[0]))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil || d.More() {
		return nil, apierror.Invalid(AuthorHeader, `want a JSON object {"id": string, "name"?: string}`)
	}
	switch {
	case a.ID == nil || *a.ID == "" || len(*a.ID) > MaxActorBytes:
		return nil, apierror.Invalid(AuthorHeader, "an id is 1 to %d bytes", MaxActorBytes)
	case a.Name != nil && len(*a.Name) > MaxActorBytes:
		return nil, apierror.Invalid(AuthorHeader, "a name is at most %d bytes", MaxActorBytes)
	}
	return &corev1.Actor{Kind: "user", Id: a.ID, Name: a.Name}, nil
}
