// SPDX-License-Identifier: AGPL-3.0-only

package apierror

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/status"
)

func TestEveryCodeAndReason(t *testing.T) {
	type want struct {
		retryable  bool
		retryAfter bool
	}
	cases := []struct {
		status int
		code   string
		reason string
		want   want
	}{
		{400, "invalid_request", "", want{}},
		{401, "unauthenticated", "expired", want{}},
		{403, "forbidden", "", want{}},
		{403, "forbidden", "sandbox_refused", want{}},
		{404, "not_found", "", want{}},
		{409, "conflict", "agent_id_exists", want{}},
		{409, "conflict", "name_exists", want{}},
		{409, "conflict", "project_not_empty", want{}},
		{409, "conflict", "model_in_use", want{}},
		{409, "conflict", "sandbox_provider_in_use", want{}},
		{409, "conflict", "sandbox_lost", want{}},
		{409, "conflict", "question_not_pending", want{}},
		{409, "conflict", "message_id_exists", want{}},
		{409, "conflict", "idempotency_key_reused", want{}},
		{409, "conflict", "request_in_progress", want{true, true}},
		{413, "payload_too_large", "", want{}},
		{416, "range_not_satisfiable", "", want{}},
		{422, "unsupported", "", want{}},
		{429, "rate_limited", "", want{true, true}},
		{500, "internal", "", want{true, false}},
		{503, "unavailable", "disconnected", want{true, false}},
		{503, "unavailable", "sleeping", want{}},
		{503, "unavailable", "wake_failed", want{}},
		{503, "unavailable", "busy", want{true, true}},
		{507, "insufficient_storage", "", want{}},
	}
	for _, c := range cases {
		e := Error{Status: c.status, Code: c.code, Reason: c.reason, Message: "m"}
		w := httptest.NewRecorder()
		Write(w, &e)
		var body struct {
			Error struct {
				Code         string          `json:"code"`
				Reason       *string         `json:"reason"`
				Retryable    bool            `json:"retryable"`
				RetryAfterMs *int64          `json:"retryAfterMs"`
				Details      json.RawMessage `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", w.Body, err)
		}
		got := body.Error
		reason := ""
		if got.Reason != nil {
			reason = *got.Reason
		}
		if w.Code != c.status || got.Code != c.code || reason != c.reason || got.Retryable != c.want.retryable ||
			(got.RetryAfterMs != nil) != c.want.retryAfter || (w.Header().Get("Retry-After") != "") != c.want.retryAfter || got.Details == nil {
			t.Errorf("%d %s(%s): %d %s Retry-After %q", c.status, c.code, c.reason, w.Code, w.Body, w.Header().Get("Retry-After"))
		}
		called := fmt.Errorf("another service: %w", status.FromProto(e.GRPCStatus().Proto()).Err())
		if hop, ok := Of(called); !ok || hop.Status != e.Status || !bytes.Equal(hop.Body(), e.Body()) {
			t.Errorf("%s(%s) comes from another service as %+v", c.code, c.reason, hop)
		}
	}
}

func TestOnlyConflictIs409(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == "sdk") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok && isApierrorType(lit.Type, f.Name.Name) {
				var status, code ast.Expr
				for _, el := range lit.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						switch k, _ := kv.Key.(*ast.Ident); {
						case k != nil && k.Name == "Status":
							status = kv.Value
						case k != nil && k.Name == "Code":
							code = kv.Value
						}
					}
				}
				if c, ok := code.(*ast.BasicLit); status != nil && is409(status) && (!ok || c.Value != `"conflict"`) {
					t.Errorf("%s: a 409 whose code is not conflict", fset.Position(lit.Pos()))
				}
				return true
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			if !isApierrorNew(call.Fun, f.Name.Name) {
				return true
			}
			code, ok := call.Args[1].(*ast.BasicLit)
			if is409(call.Args[0]) && (!ok || code.Value != `"conflict"`) {
				t.Errorf("%s: a 409 whose code is not conflict", fset.Position(call.Pos()))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func isApierrorNew(fun ast.Expr, pkg string) bool {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		x, ok := f.X.(*ast.Ident)
		return ok && x.Name == "apierror" && f.Sel.Name == "New"
	case *ast.Ident:
		return pkg == "apierror" && f.Name == "New"
	}
	return false
}

func isApierrorType(typ ast.Expr, pkg string) bool {
	switch t := typ.(type) {
	case *ast.SelectorExpr:
		x, ok := t.X.(*ast.Ident)
		return ok && x.Name == "apierror" && t.Sel.Name == "Error"
	case *ast.Ident:
		return pkg == "apierror" && t.Name == "Error"
	}
	return false
}

func is409(arg ast.Expr) bool {
	switch a := arg.(type) {
	case *ast.SelectorExpr:
		return a.Sel.Name == "StatusConflict"
	case *ast.BasicLit:
		return a.Value == "409"
	}
	return false
}
