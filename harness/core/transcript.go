// SPDX-License-Identifier: Apache-2.0

package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
)

type transcript struct {
	ID         string    `json:"id"`
	UsedTokens *int64    `json:"usedTokens,omitempty"`
	Steps      []step    `json:"steps,omitempty"`
	Pending    []Message `json:"pending,omitempty"`
	Work       workState `json:"work,omitzero"`
	Archive    []int     `json:"archive,omitempty"`
}

type step struct {
	Model   string    `json:"model"`
	Inputs  []Message `json:"inputs,omitempty"`
	Output  []Item    `json:"output,omitempty"`
	Results []result  `json:"results,omitempty"`
	Summary string    `json:"summary,omitempty"`
}

type result struct {
	CallID  string  `json:"callID"`
	Output  *string `json:"output"`
	IsError bool    `json:"isError,omitempty"`
}

func (s *session) accept(messages []Message) error {
	if len(messages) == 0 {
		return errors.New("expected at least one input")
	}
	h := s.history
	if h.ID == "" {
		h.ID = rand.Text()
	}
	for _, m := range messages {
		if m.Role == "" {
			m.Role = "user"
		}
		if m.Role != "user" && m.Role != "developer" {
			return fmt.Errorf("unsupported input role %q", m.Role)
		}
		if m.ID == "" {
			m.ID = rand.Text()
		} else if slices.ContainsFunc(h.Pending, func(p Message) bool { return p.ID == m.ID }) {
			continue
		}
		m.Images = slices.Clone(m.Images)
		for i := range m.Images {
			m.Images[i].Data = slices.Clone(m.Images[i].Data)
		}
		h.Pending = append(h.Pending, m)
	}
	return s.commit(h)
}

func (s *session) recordResult(i int, r ToolResult) error {
	h := s.history
	h.Steps = slices.Clone(h.Steps)
	last := &h.Steps[len(h.Steps)-1]
	last.Results = slices.Clone(last.Results)
	last.Results[i] = result{CallID: r.CallID, Output: &r.Output, IsError: r.IsError}
	return s.commit(h)
}
