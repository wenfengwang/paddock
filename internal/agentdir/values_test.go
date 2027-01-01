// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import "testing"

func TestCheckServerURL(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://mcp.example/mcp":   true,
		"http://localhost:3000/mcp": true,
		"http://127.0.0.1/mcp":      true,
		"http://[::1]:8080/mcp":     true,
		"${secrets.MCP_URL}/mcp":    true,
		"http://evil.example/mcp":   false,
		"http://localhost.evil/mcp": false,
		"ftp://mcp.example/mcp":     false,
		"https:///mcp":              false,
		"not a url":                 false,
	} {
		if err := CheckServerURL(url); (err == nil) != ok {
			t.Errorf("CheckServerURL(%q) = %v", url, err)
		}
	}
}
