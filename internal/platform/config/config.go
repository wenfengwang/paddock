// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"fmt"
	"log/slog"
)

// hidden is embedded in what must not be printed in any way.
type hidden struct{}

const redacted = "[redacted]"

func (hidden) String() string                { return redacted }
func (hidden) GoString() string              { return redacted }
func (hidden) Format(f fmt.State, verb rune) { fmt.Fprint(f, redacted) }
func (hidden) LogValue() slog.Value          { return slog.StringValue(redacted) }
func (hidden) MarshalText() ([]byte, error)  { return []byte(redacted), nil }

type Secret struct {
	hidden
	v string
}

func (s Secret) Value() string { return s.v }

func (s Secret) Set() bool { return s.v != "" }

func (s *Secret) UnmarshalText(b []byte) error {
	s.v = string(b)
	return nil
}
