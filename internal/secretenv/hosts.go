// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"encoding/base64"
	"strings"
)

const (
	AuthBearer = "bearer"
	AuthBasic  = "basic"
	AuthRaw    = "raw"
)

const defaultHeader = "Authorization"

type SecretHost struct {
	Host     string `json:"host"`
	Header   string `json:"header,omitempty"`
	Auth     string `json:"auth,omitempty"`
	Username string `json:"username,omitempty"`
}

func (h SecretHost) HeaderName() string {
	if h.Header == "" {
		return defaultHeader
	}
	return h.Header
}

func (h SecretHost) AuthKind() string {
	switch {
	case h.Auth != "":
		return h.Auth
	case strings.EqualFold(h.HeaderName(), defaultHeader):
		return AuthBearer
	}
	return AuthRaw
}

func (h SecretHost) HeaderValue(value string) string {
	switch h.AuthKind() {
	case AuthBearer:
		return "Bearer " + value
	case AuthBasic:
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(h.Username+":"+value))
	}
	return value
}

func Placeholder(name string) string { return "paddock-placeholder-" + name }
