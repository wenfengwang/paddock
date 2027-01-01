// SPDX-License-Identifier: AGPL-3.0-only

package ids

import (
	"crypto/sha256"
	"strings"

	"go.jetify.com/typeid"
)

func New(prefix string) string {
	return typeid.Must(typeid.WithPrefix(prefix)).String()
}

// Of is the id that the same parts always give.
func Of(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return typeid.Must(typeid.FromUUIDBytesWithPrefix(prefix, sum[:16])).String()
}

// In is the id that the copy of what id names has in an agent: of the same kind and age, and always the same.
func In(agentID, id string) string {
	prefix, _, ok := strings.Cut(id, "_")
	if !ok {
		return id
	}
	sum := sha256.Sum256([]byte(agentID + "\x00" + id))
	if first, err := typeid.FromString(id); err == nil {
		copy(sum[:6], first.UUIDBytes())
	}
	out, err := typeid.FromUUIDBytesWithPrefix(prefix, sum[:16])
	if err != nil {
		return id
	}
	return out.String()
}

func Valid(prefix, id string) bool {
	tid, err := typeid.FromString(id)
	return err == nil && tid.Prefix() == prefix
}
