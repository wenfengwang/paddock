// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package lifecycletest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	devVersion  = "0.0.0-dev"
	devPaddockd = sandboxlayout.BinDir + "/" + devVersion + "/paddockd"
)

const rootLayoutScript = `set -e
chmod 0755 ` + devPaddockd + `
ln -sfn ` + devVersion + ` ` + sandboxlayout.BinDir + `/current
mkdir -p /var/lib/paddock/run /var/lib/paddock/log /etc/paddock /home/user/workspace /home/user/.paddock/sessions
chown -R root:root /opt/paddock /var/lib/paddock /etc/paddock
chmod -R go-w /opt/paddock /var/lib/paddock /etc/paddock
chown -R user:user /home/user`

func serveRelease(t *testing.T, bin []byte) *daemonrelease.Releases {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+devVersion+"/paddockd" {
			http.NotFound(w, r)
			return
		}
		w.Write(bin)
	}))
	t.Cleanup(srv.Close)
	return daemonrelease.New(srv.URL, srv.Client())
}
