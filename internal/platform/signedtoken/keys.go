// SPDX-License-Identifier: AGPL-3.0-only

package signedtoken

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A Verifier has the public keys of an issuer, and Keys also the newest key itself, which signs.
type Verifier []ed25519.PublicKey

type Keys struct {
	sign ed25519.PrivateKey
	Verifier
}

func keyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return b64.EncodeToString(sum[:8])
}

func NewKey() (string, error) {
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	return base64.StdEncoding.EncodeToString(seed), err
}

// ParseKeys reads the seed of the key that signs, and the public keys of those before it.
func ParseKeys(list ...string) (Keys, error) {
	if len(list) == 0 {
		return Keys{}, errors.New("keys: no key")
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(list[0]))
	if err != nil {
		return Keys{}, errors.New("keys: key 1 is not base64")
	}
	if len(seed) != ed25519.SeedSize {
		return Keys{}, fmt.Errorf("keys: key 1 is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	sign := ed25519.NewKeyFromSeed(seed)
	public := base64.StdEncoding.EncodeToString(sign.Public().(ed25519.PublicKey))
	v, err := ParsePublicKeys(append([]string{public}, list[1:]...)...)
	return Keys{sign, v}, err
}

func ParsePublicKeys(list ...string) (v Verifier, err error) {
	for i, s := range list {
		pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		switch {
		case err != nil:
			return nil, fmt.Errorf("keys: key %d is not base64", i+1)
		case len(pub) != ed25519.PublicKeySize:
			return nil, fmt.Errorf("keys: key %d is not an ed25519 public key", i+1)
		case slices.ContainsFunc(v, func(earlier ed25519.PublicKey) bool { return bytes.Equal(earlier, pub) }):
			return nil, fmt.Errorf("keys: key %d repeats an earlier key", i+1)
		}
		v = append(v, pub)
	}
	if v.Empty() {
		return nil, errors.New("keys: no key")
	}
	return v, nil
}

func (v Verifier) Empty() bool { return len(v) == 0 }

// PublicKeys has a key on each line, the newest first.
func (v Verifier) PublicKeys() string {
	var b strings.Builder
	for _, pub := range v {
		b.WriteString(base64.StdEncoding.EncodeToString(pub) + "\n")
	}
	return b.String()
}

func (k Keys) PublicKey() string {
	newest, _, _ := strings.Cut(k.PublicKeys(), "\n")
	return newest
}
