// SPDX-License-Identifier: AGPL-3.0-only

package clicreds

import "strings"

type Credentials struct {
	Credential string `json:"credential,omitempty"`
	BaseURL    string `json:"baseUrl,omitempty"`
	Project    string `json:"project,omitempty"`
}

func (c Credentials) For(baseURL string) (credential, base, project string) {
	if c.BaseURL == "" {
		return "", "", ""
	}
	if baseURL != "" && strings.TrimRight(baseURL, "/") != strings.TrimRight(c.BaseURL, "/") {
		return "", "", ""
	}
	return c.Credential, c.BaseURL, c.Project
}
