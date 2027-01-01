// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

const (
	maxNameChars = 200
	maxHostBytes = 253
	minIdleSleep = 300
	maxIdleSleep = 86400
	maxURLBytes  = 512
)

var (
	publicHostRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	anyHostRE    = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

func checkName(field, name string) error {
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameChars {
		return apierror.Invalid(field, "a name is 1 to %d characters", maxNameChars)
	}
	return nil
}

func checkIdleSleep(field string, seconds int64) error {
	if seconds != 0 && (seconds < minIdleSleep || seconds > maxIdleSleep) {
		return apierror.Invalid(field, "want %d to %d seconds, or 0 for never, got %d", minIdleSleep, maxIdleSleep, seconds)
	}
	return nil
}

func checkHTTPSURL(field, s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.User != nil || len(s) > maxURLBytes {
		return "", apierror.Invalid(field, "%s must be an https URL without query or fragment, at most %d bytes", field, maxURLBytes)
	}
	return strings.TrimRight(s, "/"), nil
}

func checkPrintableKey(field, s string, min, max int) error {
	ok := len(s) >= min && len(s) <= max
	for i := 0; ok && i < len(s); i++ {
		ok = s[i] > ' ' && s[i] < 0x7f
	}
	if !ok {
		return apierror.Invalid(field, "%s must be %d to %d printable ASCII characters without space", field, min, max)
	}
	return nil
}
