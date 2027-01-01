// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"fmt"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

const forkedMessage = `Leave the inbox to %[1]s

This agent is a fork of %[1]s, which goes on handling the events of
the entries that were listed here. Their files stay. To open one for this
agent as well, list it under inbox in paddock.yaml again: it gets an address
of its own.`

// Forked makes the first commit of a fork's own, which takes the entries out
// of its inbox: both agents would handle their events otherwise.
func (s *Service) Forked(ctx context.Context, source, agentID string) error {
	_, err := s.accept(ctx, incoming{
		agentID: agentID, author: directory.ByPaddock, actor: byPaddock, eventID: ids.New("evt"), asked: true,
		make: s.commitOnLive(directory.ByPaddock, func(ctx context.Context, r *directory.Repo) (tree, message string, err error) {
			t, err := r.Tree(ctx, r.State.LiveCommit)
			if err != nil {
				return "", "", err
			}
			files, err := agentdir.Unlist(t)
			if err != nil {
				return "", "", err
			}
			if len(files) == 0 {
				return "", "", errSame
			}
			tree, err = r.Edit(ctx, r.State.LiveCommit, files)
			return tree, fmt.Sprintf(forkedMessage, source), err
		}),
	})
	return err
}
