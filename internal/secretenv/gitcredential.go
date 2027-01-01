// SPDX-License-Identifier: AGPL-3.0-only

package secretenv

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

const GitCredentialCommand = "git-credential"

func GitCredential(args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet(GitCredentialCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	host := fs.String("host", "", "")
	username := fs.String("username", "", "")
	secret := fs.String("secret", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *host == "" || *secret == "" {
		return errors.New("usage: paddockd git-credential --host HOST --username USER --secret NAME get|store|erase")
	}
	attrs := map[string]string{}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		if sc.Text() == "" {
			break
		}
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			attrs[k] = v
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	value := getenv(*secret)
	if fs.Arg(0) != "get" || attrs["protocol"] != "https" || attrs["host"] != *host || value == "" {
		return nil
	}
	_, err := fmt.Fprintf(out, "username=%s\npassword=%s\n", *username, value)
	return err
}
