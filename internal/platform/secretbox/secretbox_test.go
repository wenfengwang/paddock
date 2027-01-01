// SPDX-License-Identifier: AGPL-3.0-only

package secretbox

import (
	"encoding/base64"
	"testing"
)

func TestSealOpen(t *testing.T) {
	key := make([]byte, 32)
	sealed, err := Seal(key, "a", "value")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(key, "a", sealed); err != nil || got != "value" {
		t.Fatalf("Open = %q, %v", got, err)
	}
	if _, err := Open(key, "b", sealed); err == nil {
		t.Fatal("opened under another context")
	}
	if _, err := Open(key, "a", sealed[:5]); err == nil {
		t.Fatal("opened a short value")
	}
}

func TestOpensAStoredValue(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	stored, err := base64.StdEncoding.DecodeString("hadoFqVPOBPKvTfudT1jRQsf0AzeavUIG8zmQttDFoAPi6g=")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(key, AgentSecretContext("prj_1", "agt_1", "TOKEN"), stored); err != nil || got != "a value" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}
