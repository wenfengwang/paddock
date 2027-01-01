// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"

	"go.paddockai.dev/harness"
)

const (
	Command    = "native"
	modelToken = "PADDOCK_MODEL_TOKEN"
	toolToken  = "PADDOCK_TOOL_TOKEN"
)

func Run() error {
	return harness.Serve(context.Background(), os.Stdin, os.Stdout, workerConfig())
}

func workerConfig() func(*harness.Config) error {
	model, tool := os.Getenv(modelToken), os.Getenv(toolToken)
	err := errors.Join(os.Unsetenv(modelToken), os.Unsetenv(toolToken))
	return func(cfg *harness.Config) error {
		if err != nil {
			return fmt.Errorf("native: clear worker credentials: %w", err)
		}
		if model == "" {
			return errors.New("native: missing model credential")
		}
		if tool != "" {
			if len(cfg.Servers) == 0 || cfg.Servers[0].Kind != "http" || cfg.Servers[0].Name == "" || cfg.Servers[0].URL == "" {
				return errors.New("native: missing tool server")
			}
			cfg.Servers[0].Token = tool
		}
		cfg.Token, cfg.Env = model, os.Environ()
		cfg.Redact = func(s string) string { return paddockToken.ReplaceAllString(s, "[redacted]") }
		return nil
	}
}

var paddockToken = regexp.MustCompile(`(?i)\bpdk_at_[a-z0-9._-]+`)
