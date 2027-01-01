// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

// TestAPageWritesTheFilesOfAMessage has a page of another origin do what its browser does: it asks whether it may,
// and it says how long a file is before it sends it.
func TestAPageWritesTheFilesOfAMessage(t *testing.T) {
	e, addr, _, _ := running(t)
	agent := e.createAgent()
	do := func(method, path, body string, header http.Header) *http.Response {
		req, _ := http.NewRequestWithContext(e.ctx, method, "http://"+addr+path, strings.NewReader(body))
		req.Header = header
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	var created struct{ Session struct{ ID string } }
	if err := json.NewDecoder(do("POST", "/v1/agents/"+agent+"/sessions", `{}`, http.Header{}).Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"agents/" + agent, "sessions/" + created.Session.ID} {
		path := "/v1/" + to + "/messages/" + ids.New("msg") + "/attachments/shot.png"
		asked := do("OPTIONS", path, "", http.Header{"Origin": {"https://app.example.com"},
			"Access-Control-Request-Method": {"PUT"}, "Access-Control-Request-Headers": {"authorization,content-type"}}).Header
		if h := strings.ToLower(asked.Get("Access-Control-Allow-Headers")); asked.Get("Access-Control-Allow-Origin") != "*" ||
			!strings.Contains(asked.Get("Access-Control-Allow-Methods"), "PUT") || !strings.Contains(h, "authorization") || !strings.Contains(h, "content-type") {
			t.Errorf("%s: a browser is told %v", to, asked)
		}

		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(wait))
		before := e.runtime.files.Load()
		fmt.Fprintf(c, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Type: image/png\r\nContent-Length: %d\r\n\r\n", path, addr, 20<<20+1)
		if res, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || res.StatusCode != http.StatusRequestEntityTooLarge ||
			res.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: a file of more than 20 MiB, before a byte of it is sent: %v, %v", to, res, err)
		}
		if n := e.runtime.files.Load(); n != before {
			t.Errorf("%s: the sandbox was asked for a file that is too large", to)
		}
		if res := do("PUT", path, "png", http.Header{"Content-Type": {"image/png"}}); res.StatusCode != 200 || e.runtime.files.Load() != before+1 {
			t.Errorf("%s: a file gets %s, and the sandbox %d files", to, res.Status, e.runtime.files.Load()-before)
		}
	}
}
