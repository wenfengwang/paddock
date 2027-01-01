// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

var errAnotherAgent = errors.New("sandbox: the credential is for another agent")

func CredentialCheck(keysFile, agentID string, now func() time.Time) func(string) error {
	return func(credential string) error {
		text, err := os.ReadFile(keysFile)
		if err != nil {
			return fmt.Errorf("sandbox: read the runtime's keys: %w", err)
		}
		v, err := signedtoken.ParsePublicKeys(strings.Fields(string(text))...)
		if err != nil {
			return err
		}
		c, err := v.Verify(credential, signedtoken.AudienceSandbox, now())
		if err != nil {
			return err
		}
		if c.Subject != agentID {
			return errAnotherAgent
		}
		return nil
	}
}
