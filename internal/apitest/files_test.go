// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"net/url"
	"slices"
	"testing"

	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

func TestFiles(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	base := "/v1/agents/" + agentID + "/files"
	const file = "/v1/agents/{agentId}/files/{path}"

	w := e.do(call{method: "PUT", pattern: file, path: base + "/notes/todo.md", raw: []byte("0123456789"), ctype: "text/markdown"})
	e.want(w, 200, "")
	if got := w.json(t); got["path"] != "/home/user/workspace/notes/todo.md" || got["type"] != "file" || got["size"] != float64(10) || got["mode"] != "0644" || got["target"] != nil {
		t.Fatalf("written %s", w.body)
	}
	r, err := e.runtime.Record(e.ctx, agentID)
	if err != nil || r == nil || r.State != rtlifecycle.Awake {
		t.Fatalf("the write did not wake the sandbox: %+v %v", r, err)
	}
	sb := e.sandboxes.Sandbox(r.SandboxID)
	if content, ok := sb.File("/home/user/workspace/notes/todo.md"); !ok || string(content) != "0123456789" {
		t.Fatalf("the sandbox has %q", content)
	}
	if !slices.Contains(sb.Holds(), "file WriteFile") {
		t.Fatalf("holds %v", sb.Holds())
	}

	read := e.do(call{method: "GET", pattern: file, path: base + "/notes/todo.md"})
	if read.status != 200 || string(read.body) != "0123456789" {
		t.Fatalf("read %d %q", read.status, read.body)
	}
	ranged := e.do(call{method: "GET", pattern: file, path: base + "/notes/todo.md", headers: map[string]string{"Range": "bytes=2-4"}})
	if ranged.status != 206 || string(ranged.body) != "234" || ranged.header.Get("Content-Range") != "bytes 2-4/10" {
		t.Fatalf("ranged %d %q %v", ranged.status, ranged.body, ranged.header)
	}
	suffix := e.do(call{method: "GET", pattern: file, path: base + "/notes/todo.md", headers: map[string]string{"Range": "bytes=-3"}})
	if suffix.status != 206 || string(suffix.body) != "789" {
		t.Fatalf("suffix %d %q", suffix.status, suffix.body)
	}
	e.want(e.do(call{method: "PUT", pattern: file, path: base + "/notes/todo.md", raw: make([]byte, 100<<20+1), headers: map[string]string{"Expect": "100-continue"}}), 413, "payload_too_large")
	if content, _ := sb.File("/home/user/workspace/notes/todo.md"); string(content) != "0123456789" {
		t.Fatalf("a write that is too large leaves %q", content)
	}
	e.want(e.do(call{method: "GET", pattern: file, path: base + "/notes/todo.md", headers: map[string]string{"Range": "bytes=10-"}}), 416, "range_not_satisfiable")
	e.want(e.do(call{method: "GET", pattern: file, path: base + "/notes/nope.md"}), 404, "not_found")
	e.want(e.do(call{method: "GET", pattern: file, path: base + "/notes%2F..%2Fetc"}), 400, "invalid_request")

	abs := e.do(call{method: "PUT", pattern: file, path: base + "/" + url.PathEscape("/tmp/x.txt"), raw: []byte("x")})
	e.want(abs, 200, "")
	if abs.json(t)["path"] != "/tmp/x.txt" {
		t.Fatalf("absolute write %s", abs.body)
	}
	if got := e.do(call{method: "GET", pattern: file, path: base + "/" + url.PathEscape("/tmp/x.txt")}); string(got.body) != "x" {
		t.Fatalf("absolute read %q", got.body)
	}

	e.want(e.do(call{method: "PUT", pattern: file, path: base + "/notes/b.md", raw: []byte("b")}), 200, "")
	list := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: base + "?path=notes&limit=1"})
	e.want(list, 200, "")
	page := list.json(t)
	if d := page["data"].([]any); len(d) != 1 || d[0].(map[string]any)["path"] != "/home/user/workspace/notes/b.md" || page["nextCursor"] == nil {
		t.Fatalf("first page %s", list.body)
	}
	page = e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: base + "?path=notes&limit=1&cursor=" + page["nextCursor"].(string)}).json(t)
	if d := page["data"].([]any); len(d) != 1 || d[0].(map[string]any)["path"] != "/home/user/workspace/notes/todo.md" || page["nextCursor"] != nil {
		t.Fatalf("second page %v", page)
	}

	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: base + "?path=notes/../.."}), 400, "invalid_request")

	e.want(e.do(call{method: "DELETE", pattern: file, path: base + "/notes/b.md"}), 204, "")
	if _, ok := sb.File("/home/user/workspace/notes/b.md"); ok {
		t.Fatal("the file was not deleted")
	}
	e.want(e.do(call{method: "DELETE", pattern: file, path: base + "/notes/b.md"}), 404, "not_found")
	e.want(e.do(call{method: "DELETE", pattern: file, path: base + "/notes"}), 409, "conflict")
	e.want(e.do(call{method: "DELETE", pattern: file, path: base + "/notes/todo.md?recursive=true"}), 204, "")

	reader := e.token(agentID, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"files:read"}})
	e.want(e.do(call{method: "GET", pattern: file, path: base + "/" + url.PathEscape("/tmp/x.txt"), cred: reader}), 200, "")
	e.want(e.do(call{method: "PUT", pattern: file, path: base + "/a.md", raw: []byte("a"), cred: reader}), 403, "forbidden")
	writer := e.token(agentID, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"files:read", "files:write"}})
	e.want(e.do(call{method: "PUT", pattern: file, path: base + "/a.md", raw: []byte("a"), cred: writer}), 200, "")
}
