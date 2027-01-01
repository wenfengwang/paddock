// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/pgembed"
)

const starter = `deployment:
  name: local
  public_url: http://127.0.0.1:8080
database:
  embedded: { port: %d, password: %q }
keys:
  token: [%q]
  runtime: [%q]
  encryption: %q
  deployment_secret: %q
server:
  listen: { http: "127.0.0.1:8080", grpc: "127.0.0.1:9443" }
gateway:
  public_addr: "127.0.0.1:9443"
models:
  public_url: http://127.0.0.1:8080/models
  # providers:
  #   - { name: anthropic, protocols: [anthropic], api_key: … }
  catalog: %s
sandbox:
  providers:
    - { name: local, kind: local, default: true }
`

func EnsureConfig(path string) (created bool, err error) {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	random := func(size int) []byte {
		b := make([]byte, size)
		rand.Read(b)
		return b
	}
	key := func() string { return base64.StdEncoding.EncodeToString(random(32)) }
	body := fmt.Sprintf(starter, freePostgresPort(), hex.EncodeToString(random(24)), key(), key(), key(),
		base64.RawURLEncoding.EncodeToString(random(32)), modelcatalog.Starter())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err == nil {
		_, err = f.WriteString(body)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		os.Remove(path)
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}

func freePostgresPort() int {
	for _, port := range []int{pgembed.DefaultPort, 0} {
		ln, err := net.Listen("tcp", net.JoinHostPort(DefaultHost, strconv.Itoa(port)))
		if err != nil {
			continue
		}
		port = ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		return port
	}
	return pgembed.DefaultPort
}

func fileHash(path string) string {
	b, _ := os.ReadFile(path)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func warnings(f *config.File, path string) []string {
	var out []string
	for _, w := range f.Warnings(config.RoleServer) {
		if w == config.WarningNoModelProvider {
			w = fmt.Sprintf("no deployment model is bound, so agents can only use the models of project providers: configure models.catalog and models.providers in %s and run paddock server restart, or add one to a project with paddock model-providers create, effective at once", path)
		}
		out = append(out, w)
	}
	return out
}
