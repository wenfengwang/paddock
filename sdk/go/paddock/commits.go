// SPDX-License-Identifier: Apache-2.0

package paddock

import "context"

// Revert takes back what a commit changed, with a commit of its own whose
// message names it. commit is an id, or at least its first 7 characters. A
// commit is 409 conflict with reason revert when a later one changed the
// same place. Create with Revert set also takes a Message and a Parent.
func (h *Commits) Revert(ctx context.Context, commit string, opts ...WriteOption) (*AgentCommit, error) {
	return h.Create(ctx, CreateCommitRequest{Revert: &commit}, opts...)
}

// Read returns the bytes of a file, by its path in the directory, such as
// paddock.yaml or skills/review/SKILL.md.
func (h *Definition) Read(ctx context.Context, path string) ([]byte, error) {
	return readBytes(ctx, h.t, h.file(path))
}
