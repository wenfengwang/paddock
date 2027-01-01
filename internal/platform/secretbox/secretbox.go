// SPDX-License-Identifier: AGPL-3.0-only

package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
)

func aead(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secret cipher: %w", err)
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func Seal(key []byte, context, value string) ([]byte, error) {
	a, err := aead(key)
	if err != nil {
		return nil, err
	}
	return a.Seal(nil, nil, []byte(value), []byte(context)), nil
}

func Open(key []byte, context string, sealed []byte) (string, error) {
	a, err := aead(key)
	if err != nil {
		return "", err
	}
	plain, err := a.Open(nil, nil, sealed, []byte(context))
	if err != nil {
		return "", errors.New("stored value does not decrypt")
	}
	return string(plain), nil
}

func AgentSecretContext(project, agentID, name string) string {
	return "secret/" + project + "/agent/" + agentID + "/" + name
}

func SandboxProviderContext(project, id string) string {
	return "sandbox-provider/" + project + "/" + id
}
