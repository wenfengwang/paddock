// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type historyBlock struct {
	Entries []historyEntry `json:"entries"`
}

func (h transcript) pageOffset(page int) int {
	if page == 0 {
		return 0
	}
	return h.Archive[page-1]
}

func (s *session) archivePrefix(h *transcript, n int) error {
	if s.child {
		return nil
	}
	page := len(h.Archive)
	entries := s.historyEntries(h.Steps[:n], h.pageOffset(page))
	if len(entries) == 0 {
		return nil
	}
	if err := s.save(historyKey(h.ID, page), historyBlock{entries}); err != nil {
		return fmt.Errorf("archive history: %w", err)
	}
	h.Archive = append(h.Archive, entries[len(entries)-1].Index)
	return nil
}

func (s *session) historyPage(page int) ([]historyEntry, error) {
	h := s.history
	offset := h.pageOffset(page)
	if page == len(h.Archive) {
		return s.historyEntries(h.Steps, offset), nil
	}
	data, err := s.store.Load(s.ctx, historyKey(h.ID, page))
	if err != nil {
		return nil, errors.New("history segment unavailable")
	}
	var block historyBlock
	if json.Unmarshal(data, &block) != nil {
		return nil, errors.New("invalid history segment")
	}
	return block.Entries, nil
}

var historyCredential = regexp.MustCompile(`(?i)\b(?:Bearer\s+[a-z0-9._~+/=-]+|sk-[a-z0-9_-]{20,}|data:image/[^,\s]+;base64,[a-z0-9+/=]+)`)

func (s *session) historyEntries(steps []step, offset int) []historyEntry {
	var entries []historyEntry
	visible := func(text string) string {
		text = strings.ToValidUTF8(text, "?")
		if s.config.Redact != nil {
			text = s.config.Redact(text)
		}
		return historyCredential.ReplaceAllString(text, "[redacted]")
	}
	add := func(role, tool, text string) {
		if text != "" {
			entries = append(entries, historyEntry{Index: offset + len(entries) + 1, Role: role, Tool: visible(tool), Text: visible(text)})
		}
	}
	for _, step := range steps {
		if step.Summary != "" {
			continue
		}
		for _, in := range step.Inputs {
			if in.ID != "" && in.Role == "user" {
				add("user", "", in.Text)
			}
		}
		calls := make(map[string]string, len(step.Results))
		for _, item := range step.Output {
			if item.visibleText() {
				add("assistant", "", item.Text)
			} else if item.Call != nil {
				calls[item.Call.ID] = item.Call.Name
			}
		}
		for _, r := range step.Results {
			if name := calls[r.CallID]; name != "" && name != "History" && r.Output != nil {
				add("tool", name, *r.Output)
			}
		}
	}
	return entries
}
