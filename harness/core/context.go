// SPDX-License-Identifier: Apache-2.0

package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// CheckModel reports why no request can be made with the model and effort.
func CheckModel(models map[string]ModelInfo, model, effort string) error {
	if strings.TrimSpace(model) == "" {
		return errors.New("a model is required")
	}
	if effort != "" && !slices.Contains(models[model].Efforts, effort) {
		return fmt.Errorf("model %q does not offer effort %q", model, effort)
	}
	return nil
}

// modelContext reports a model's usable input window and automatic
// compaction threshold before any tokens have been measured.
func modelContext(info ModelInfo) Context {
	window := info.ContextWindow
	if info.MaxInputTokens > 0 && (window <= 0 || info.MaxInputTokens < window) {
		window = info.MaxInputTokens
	}
	if window <= 0 {
		return Context{}
	}
	threshold := window - window/5
	return Context{WindowTokens: window, ThresholdTokens: &threshold}
}

func (s *session) setModel(model, effort string) {
	s.base.Model, s.base.Effort = model, effort
	s.live = modelContext(s.config.Models[model])
	s.live.UsedTokens = s.measuredTokens()
}

func (s *session) measuredTokens() *int64 {
	steps := s.history.Steps
	if len(steps) == 0 || steps[len(steps)-1].Model != s.base.Model {
		return nil
	}
	return s.history.UsedTokens
}

func (s *session) needsCompact() bool {
	used, limit := s.history.UsedTokens, s.live.ThresholdTokens
	return used != nil && limit != nil && *used >= *limit
}
