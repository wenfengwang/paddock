// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func EchoMCPServer(t testing.TB) (string, []string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	return "python3", []string{filepath.Join(RepoRoot(t), "agentsdk", "internal", "testenv", "mcp", "echo.py")}
}
