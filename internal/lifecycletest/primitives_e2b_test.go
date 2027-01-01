// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package lifecycletest

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

type withPaddockd struct {
	*e2b.Provider
	bin string
}

const diagnoseScript = `ps -eo pid,user,args | grep -v ' \[' ; tail -n 40 /var/lib/paddock/log/*.log; (ss -ltnp || netstat -ltnp) 2>&1 | head -20`

func (p withPaddockd) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	req.Image = "base"
	id, err := p.Provider.Create(ctx, req)
	if err != nil {
		return "", err
	}
	bin, err := os.ReadFile(p.bin)
	if err != nil {
		return "", err
	}
	return id, installPaddockd(ctx, p.Provider, id, bin)
}

func installPaddockd(ctx context.Context, p *e2b.Provider, id string, bin []byte) error {
	upload, err := p.Upload(ctx, id, bin)
	if err != nil {
		return fmt.Errorf("upload paddockd: %w", err)
	}
	res, err := p.RunRoot(ctx, id, "install -D -m 0755 "+upload+" "+devPaddockd+" && rm "+upload+" || exit\n"+rootLayoutScript)
	if err = cmp.Or(err, res.Failed()); err != nil {
		return fmt.Errorf("prepare the sandbox: %w", err)
	}
	return nil
}

func TestSandboxPrimitivesOnE2B(t *testing.T) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("E2B_API_KEY not set")
	}
	bin := buildPaddockd(t, "linux", "amd64")
	release, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	p := withPaddockd{Provider: e2b.NewProvider(key, "e2b.app", http.DefaultClient, serveRelease(t, release)), bin: bin}
	s := newStack(t, p, true, apiFake{}, 3*time.Minute)
	t.Cleanup(func() {
		r, err := s.rt.Record(context.Background(), s.agent)
		if !t.Failed() || err != nil || r == nil || r.SandboxID == "" {
			return
		}
		res, err := p.RunRoot(context.Background(), r.SandboxID, diagnoseScript)
		t.Logf("the sandbox's state (%v):\n%s%s", err, res.Stdout, res.Stderr)
	})
	primitives(t, s, nil, nil, nil)
	if res := s.exec("sh", "-c", `printf '%s\n' "$NODE_EXTRA_CA_CERTS" "$REQUESTS_CA_BUNDLE" "$SSL_CERT_FILE"`); res.Stdout != strings.Repeat(e2b.SystemCABundle+"\n", 3) {
		t.Fatalf("the CA variables of an exec: %+v", res)
	}
}
