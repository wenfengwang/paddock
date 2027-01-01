// SPDX-License-Identifier: AGPL-3.0-only

package leaktest

import (
	"net"
	"regexp"
	"strings"
	"testing"
)

var (
	ipv4     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6     = regexp.MustCompile(`\[?[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}\]?`)
	hostname = regexp.MustCompile(`\b[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`)
	hostPort = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9.-]*:\d{1,5}\b`)
)

func NoForeignAddresses(t testing.TB, body string, allowed ...string) {
	t.Helper()
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[strings.ToLower(hostOf(a))] = true
	}
	for _, found := range Addresses(body) {
		if !ok[strings.ToLower(hostOf(found))] {
			t.Errorf("%q names %q, which the request did not supply", body, found)
		}
	}
}

func Addresses(s string) []string {
	var out []string
	out = append(out, ipv4.FindAllString(s, -1)...)
	for _, m := range ipv6.FindAllString(s, -1) {
		if net.ParseIP(strings.Trim(m, "[]")) != nil {
			out = append(out, m)
		}
	}
	for _, m := range hostname.FindAllString(s, -1) {
		if !strings.HasPrefix(m, "config.") {
			out = append(out, m)
		}
	}
	out = append(out, hostPort.FindAllString(s, -1)...)
	return out
}

func hostOf(a string) string {
	if h, _, err := net.SplitHostPort(a); err == nil {
		return h
	}
	return strings.Trim(a, "[]")
}
