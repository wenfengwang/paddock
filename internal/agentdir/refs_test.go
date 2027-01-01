// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import "testing"

func TestReferences(t *testing.T) {
	for _, c := range []struct{ text, want, err string }{
		{text: "https://example.com/", want: "https://example.com/"},
		{text: "https://${env.REGION}.example.com/?q=$${env.REGION}", want: "https://<env REGION>.example.com/?q=${env.REGION}"},
		{text: "${secrets.USER}:${secrets.TOKEN}", want: "<secrets USER>:<secrets TOKEN>"},
		{text: "${secrets.TOKEN} ${TOKEN}", err: "has ${TOKEN}, which is not ${secrets.NAME}. For a literal ${, write $${"},
		{text: "Bearer ${secrets.TOKEN", err: "has ${…}, which is not ${secrets.NAME}. For a literal ${, write $${"},
	} {
		got, err := expand(c.text, func(kind, name string) string { return "<" + kind + " " + name + ">" })
		if got != c.want || (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
			t.Errorf("%q is %q, %v", c.text, got, err)
		}
	}
}
