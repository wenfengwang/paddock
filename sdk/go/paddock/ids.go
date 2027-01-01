// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"time"
	"unicode/utf8"
)

const crockford = "0123456789abcdefghjkmnpqrstvwxyz"

func ulid(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	_, _ = rand.Read(b[6:])
	return base32(b)
}

func base32(b [16]byte) string {
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	out := make([]byte, 26)
	for k := 25; k >= 0; k-- {
		out[k] = crockford[lo&0x1f]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out)
}

// NewMessageID returns a new message id, msg_ and a ULID. A message write
// that names it is recognized as a retry for as long as the log exists.
func NewMessageID() string { return "msg_" + ulid(time.Now()) }

// NewAgentID returns a new agent id, agt_ and a ULID, for a client that
// derives something from the id before the agent exists.
func NewAgentID() string { return "agt_" + ulid(time.Now()) }

const messageIDDomain = "paddock.message-id.v1"

// MessageIDFrom returns the msg_ id derived from seed, the same in every
// SDK: the first 16 bytes of SHA-256 of "paddock.message-id.v1", a zero
// byte and the seed in UTF-8, as 26 characters of base32. A resend with the
// same seed, from any process, hits the same message. The seed is 1 to 1024
// characters of valid UTF-8; another is 400 invalid_request with field
// seed, and nothing is sent.
func MessageIDFrom(seed string) (string, error) {
	if n := utf8.RuneCountInString(seed); n < 1 || n > 1024 || !utf8.ValidString(seed) {
		return "", inputError("seed", "a seed is 1 to 1024 characters of valid UTF-8")
	}
	sum := sha256.Sum256(append(append([]byte(messageIDDomain), 0), seed...))
	var b [16]byte
	copy(b[:], sum[:16])
	return "msg_" + base32(b), nil
}
