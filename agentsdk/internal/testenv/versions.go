// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const VersionsFile = "harness-versions.json"

type Versions struct {
	Claude string `json:"claude"`
	Codex  string `json:"codex"`
	Pi     string `json:"pi"`
}

func LoadVersions(root string) (Versions, error) {
	path := filepath.Join(root, VersionsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return Versions{}, fmt.Errorf("read harness versions: %w", err)
	}
	var v Versions
	if err := json.Unmarshal(data, &v); err != nil {
		return Versions{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if v.Claude == "" || v.Codex == "" || v.Pi == "" {
		return Versions{}, errors.New("parse " + path + ": claude, codex, and pi pins are required")
	}
	return v, nil
}
