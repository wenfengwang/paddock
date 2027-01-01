// SPDX-License-Identifier: AGPL-3.0-only

package docstest

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
)

func TestAReverseProxySendsEveryRouteToItsService(t *testing.T) {
	page, err := os.ReadFile("../platform/server-configuration.mdx")
	if err != nil {
		t.Fatal(err)
	}
	rows := regexp.MustCompile("(?m)^\\| `(/v1/.*)` \\| `(paddock-.*)` \\|$").FindAllStringSubmatch(string(page), -1)
	glob := strings.NewReplacer("/**", "(/.*)?", "*", "[^/]+")
	used := map[int]bool{}
	for service, patterns := range map[string][]string{
		"paddock-api":     publicapi.New(publicapi.Options{}).Routes().Patterns(),
		"paddock-gateway": append(public.New(public.Options{}).Patterns(), "POST "+inbox.AddressPath+"{address}"),
	} {
		for _, p := range patterns {
			_, path, _ := strings.Cut(p, " ")
			i := slices.IndexFunc(rows, func(row []string) bool {
				return regexp.MustCompile("^" + glob.Replace(row[1]) + "$").MatchString(path)
			})
			if i < 0 || rows[i][2] != service {
				t.Errorf("%s is a route of %s, and platform/server-configuration.mdx says otherwise", p, service)
			}
			used[i] = true
		}
	}
	for i, row := range rows {
		if !used[i] {
			t.Errorf("platform/server-configuration.mdx names %s, which no route has", row[1])
		}
	}
}
