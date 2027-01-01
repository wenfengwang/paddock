// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
)

// TranscriptKey is the key under which a Store holds conversation id, as of
// its last commit.
func TranscriptKey(id string) string { return "transcript:" + id }

func historyKey(id string, page int) string { return fmt.Sprintf("history:%d:%s", page, id) }

func (s *session) save(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode private state: %w", err)
	}
	if err := s.store.Save(s.ctx, key, data); err != nil {
		return fmt.Errorf("save private state: %w", err)
	}
	return nil
}

func (s *session) commit(h transcript) error {
	if err := s.save(TranscriptKey(h.ID), h); err != nil {
		return fmt.Errorf("commit conversation: %w", err)
	}
	s.history = h
	s.live.UsedTokens = s.measuredTokens()
	return nil
}

func resume(ctx context.Context, store Store, id string) (transcript, error) {
	data, err := store.Load(ctx, TranscriptKey(id))
	if errors.Is(err, fs.ErrNotExist) {
		return transcript{}, fmt.Errorf("%w: load conversation: %w", ErrConversationLost, err)
	}
	if err != nil {
		return transcript{}, fmt.Errorf("load conversation: %w", err)
	}
	var h transcript
	if err := json.Unmarshal(data, &h); err != nil || h.ID != id {
		return transcript{}, fmt.Errorf("%w: invalid conversation checkpoint", ErrConversationLost)
	}
	return h, nil
}
