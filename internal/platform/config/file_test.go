// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/sandboxkind"
)

func b64(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

func pubOf(b byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, 32)).Public().(ed25519.PublicKey))
}

var (
	tokenSeed   = b64(1)
	tokenPrev   = b64(2)
	runtimeSeed = b64(3)
	encKey      = b64(4)
)

var hosted = fmt.Sprintf(`deployment:
  name: production
  public_url: https://api.example.com/
  log_level: warn
database:
  url: postgres://paddock:db-SECRET@db:5432/paddock?sslmode=require
keys:
  token: [%s, %s]
  runtime: [%s]
  encryption: %s
  deployment_secret: deployment-SECRET-0123456789abcdef
api:
  listen: { http: ":8081", grpc: ":9091" }
  internal_addr: "api.internal:9090"
gateway:
  listen: { http: ":8082", grpc: ":9092", daemon: ":9444" }
  internal_addr: "gateway.internal:9090"
  public_addr: "gateway.example.com:443"
  instance_addr: "10.0.0.5:9092"
  daemon_release_version: "0.2.0"
runtime:
  listen: { http: ":8083", grpc: ":9093" }
  internal_addr: "runtime.internal:9090"
  daemon_releases_url: https://releases.example.com/paddockd
  provider_blocked_cidrs: [127.0.0.0/8, "::1/128"]
models:
  listen: ":4001"
  shutdown_seconds: 45
  public_url: https://models.example.com/models
  providers:
    - { name: anthropic, protocols: [anthropic], api_key: sk-ant-SECRET }
    - { name: proxy, protocols: [openai], api_key: sk-proxy-SECRET, base_url: "https://llm.example.com/" }
  catalog:
    claude-opus-5-5: { provider: anthropic, context_window: 1000000, max_output_tokens: 128000, efforts: [low, high], default_effort: high, speeds: [standard] }
    claude-sonnet-5-5: { provider: anthropic }
    gpt-5.5: { provider: proxy, max_input_tokens: 1000, max_output_tokens: 100, non_streaming_max_output_tokens: 50 }
sandbox:
  providers:
    - { name: e2b, kind: e2b, default: true, api_key: e2b-SECRET, domain: e2b.example.com, image: tmpl, idle_sleep_seconds: 0 }
    - { name: ibox, kind: instabox, api_key: ibox-SECRET, endpoint: "https://ibox.example.com", image: snap }
`, tokenSeed, tokenPrev, runtimeSeed, encKey)

var starter = fmt.Sprintf(`deployment:
  name: local
  public_url: http://127.0.0.1:8080
database:
  embedded: { port: 25432, password: pg-SECRET }
keys:
  token: [%s]
  runtime: [%s]
  encryption: %s
  deployment_secret: deployment-SECRET-0123456789abcdef
server:
  listen: { http: "127.0.0.1:8080", grpc: "127.0.0.1:9443" }
gateway:
  public_addr: "127.0.0.1:9443"
models:
  public_url: http://127.0.0.1:8080/models
  # providers:
  #   - { name: anthropic, protocols: [anthropic], api_key: … }
sandbox:
  providers:
    - { name: local, kind: local, default: true }
`, tokenSeed, runtimeSeed, encKey)

var gatewayFile = strings.Replace(hosted, "  runtime: ["+runtimeSeed+"]\n", "  runtime_public: ["+pubOf(3)+"]\n", 1)

const sandboxRefused = "sandbox: only the runtime reads it; list sandbox instances in the runtime's file"

const hostedRoles = RoleAPI | RoleDefaultAuthPlugin | RoleGateway | RoleRuntime | RoleModels

var secrets = []string{"SECRET", tokenSeed, runtimeSeed, encKey}

type op struct {
	path  string
	value any
	del   bool
}

func set(path string, v any) op { return op{path: path, value: v} }
func del(path string) op        { return op{path: path, del: true} }

var segRE = regexp.MustCompile(`([^.\[\]]+)|\[(\d+)\]`)

func edit(t *testing.T, base string, ops ...op) string {
	t.Helper()
	var doc any
	if err := yaml.Unmarshal([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	for _, o := range ops {
		var segs []any
		for _, m := range segRE.FindAllStringSubmatch(o.path, -1) {
			if m[2] != "" {
				i, _ := strconv.Atoi(m[2])
				segs = append(segs, i)
			} else {
				segs = append(segs, m[1])
			}
		}
		doc = apply(t, doc, segs, o)
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func apply(t *testing.T, cur any, segs []any, o op) any {
	t.Helper()
	switch s := segs[0].(type) {
	case string:
		m, _ := cur.(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		if len(segs) == 1 {
			if o.del {
				delete(m, s)
			} else {
				m[s] = o.value
			}
			return m
		}
		m[s] = apply(t, m[s], segs[1:], o)
		return m
	case int:
		l, _ := cur.([]any)
		for len(l) <= s {
			l = append(l, nil)
		}
		if len(segs) == 1 {
			if o.del {
				return slices.Delete(l, s, s+1)
			}
			l[s] = o.value
			return l
		}
		l[s] = apply(t, l[s], segs[1:], o)
		return l
	}
	t.Fatalf("bad path %q", o.path)
	return nil
}

func schemaAccepts(t *testing.T, data string) bool {
	t.Helper()
	value, _, ps := decodeYAML([]byte(data))
	if len(ps) > 0 {
		t.Fatalf("decode: %v", ps)
	}
	return compile(jsonschema.NewCompiler()).Validate(value) == nil
}

func resolve(root, s map[string]any) map[string]any {
	ref, _ := s["$ref"].(string)
	def, _ := lookup(root, strings.Split(strings.TrimPrefix(ref, "#/"), "/")...).(map[string]any)
	out := maps.Clone(def)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, s)
	return out
}

func TestHostedFile(t *testing.T) {
	f, ps := Parse([]byte(hosted), hostedRoles)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	if f.Deployment.Name != "production" || f.Deployment.PublicURL != "https://api.example.com" || f.Deployment.LogLevel != slog.LevelWarn {
		t.Errorf("deployment = %+v", f.Deployment)
	}
	if f.Database.URL.Value() != "postgres://paddock:db-SECRET@db:5432/paddock?sslmode=require" {
		t.Errorf("database.url = %q", f.Database.URL.Value())
	}
	if f.Keys.DeploymentSecret.Value() != "deployment-SECRET-0123456789abcdef" {
		t.Errorf("deployment_secret = %q", f.Keys.DeploymentSecret.Value())
	}
	if !bytes.Equal(f.Keys.Encryption.Bytes(), bytes.Repeat([]byte{4}, 32)) {
		t.Errorf("encryption = %x", f.Keys.Encryption.Bytes())
	}
	if got, want := f.Keys.Token.Verifier().PublicKeys(), pubOf(1)+"\n"+tokenPrev+"\n"; got != want {
		t.Errorf("token public keys = %q, want %q", got, want)
	}
	if f.Keys.Token.Keys().Empty() || f.Keys.Runtime.Keys().Empty() {
		t.Error("a key list has no signing key")
	}
	if got, want := f.Keys.Runtime.Verifier().PublicKeys(), pubOf(3)+"\n"; got != want {
		t.Errorf("runtime public keys = %q, want %q", got, want)
	}
	if f.API != (API{Listen: ServiceListen{HTTP: ":8081", GRPC: ":9091"}, InternalAddr: "api.internal:9090"}) {
		t.Errorf("api = %+v", f.API)
	}
	if f.Gateway != (Gateway{Listen: GatewayListen{":8082", ":9092", ":9444"}, InternalAddr: "gateway.internal:9090", PublicAddr: "gateway.example.com:443", InstanceAddr: "10.0.0.5:9092", DaemonReleaseVersion: "0.2.0"}) {
		t.Errorf("gateway = %+v", f.Gateway)
	}
	wantCIDRs := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	if f.Runtime.Listen != (ServiceListen{":8083", ":9093"}) || f.Runtime.DaemonReleasesURL != "https://releases.example.com/paddockd" || !slices.Equal(f.Runtime.ProviderBlockedCIDRs, wantCIDRs) {
		t.Errorf("runtime = %+v", f.Runtime)
	}
	if f.Models.ShutdownSeconds != 45 {
		t.Errorf("models.shutdown_seconds = %d", f.Models.ShutdownSeconds)
	}
	wantModels := []ModelProvider{
		{Name: "anthropic", Protocols: []string{ProtocolAnthropic}, BaseURL: "https://api.anthropic.com"},
		{Name: "proxy", Protocols: []string{ProtocolOpenAI}, BaseURL: "https://llm.example.com"},
	}
	if len(f.Models.Providers) != 2 {
		t.Fatalf("models.providers = %+v", f.Models.Providers)
	}
	for i, w := range wantModels {
		g := f.Models.Providers[i]
		if g.Name != w.Name || !slices.Equal(g.Protocols, w.Protocols) || g.BaseURL != w.BaseURL {
			t.Errorf("models.providers[%d] = %+v, want %+v", i, g, w)
		}
	}
	if f.Models.Providers[0].APIKey.Value() != "sk-ant-SECRET" {
		t.Errorf("api_key = %q", f.Models.Providers[0].APIKey.Value())
	}
	if want := []SandboxProvider{
		{Name: "e2b", Kind: SandboxE2B, Default: true, APIKey: Secret{v: "e2b-SECRET"}, Domain: "e2b.example.com", Image: "tmpl"},
		{Name: "ibox", Kind: SandboxInstaBox, IdleSleepSeconds: 600, APIKey: Secret{v: "ibox-SECRET"}, Endpoint: "https://ibox.example.com", Image: "snap"},
	}; !slices.Equal(f.Sandbox.Providers, want) {
		t.Errorf("sandbox.providers = %+v, want %+v", f.Sandbox.Providers, want)
	}
	if f.Server != (Server{}) {
		t.Errorf("a hosted file has server = %+v", f.Server)
	}
	if !SandboxE2B.Remote() || !SandboxInstaBox.Remote() || SandboxLocal.Remote() {
		t.Error("Remote")
	}
}

func TestRuntimeVerifier(t *testing.T) {
	want := pubOf(3) + "\n" + b64(5) + "\n"
	for name, keys := range map[string]op{
		"keys.runtime":        set("keys.runtime", []any{runtimeSeed, b64(5)}),
		"keys.runtime_public": set("keys.runtime_public", []any{pubOf(3), b64(5)}),
	} {
		t.Run(name, func(t *testing.T) {
			f, ps := Parse([]byte(edit(t, hosted, del("sandbox"), del("keys.runtime"), keys)), RoleGateway)
			if ps != nil {
				t.Fatalf("problems:\n%v", ps)
			}
			if got := f.Keys.RuntimeVerifier().PublicKeys(); got != want {
				t.Errorf("public keys = %q, want %q", got, want)
			}
		})
	}
}

func TestDefaults(t *testing.T) {
	minimal := edit(t, hosted,
		del("deployment.log_level"), del("api"), del("gateway.listen"), del("gateway.internal_addr"), del("gateway.instance_addr"),
		del("runtime.listen"), del("runtime.internal_addr"), del("runtime.provider_blocked_cidrs"),
		del("models.listen"), del("models.shutdown_seconds"), del("models.providers"), del("models.catalog"), del("sandbox"), del("gateway.daemon_release_version"), del("runtime.daemon_releases_url"),
	)
	f, ps := Parse([]byte(minimal), hostedRoles)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	if f.Deployment.LogLevel != slog.LevelInfo {
		t.Errorf("log_level = %s", f.Deployment.LogLevel)
	}
	if f.API != (API{Listen: ServiceListen{":8080", ":9090"}, InternalAddr: "api:9090"}) {
		t.Errorf("api = %+v", f.API)
	}
	if f.Gateway.Listen != (GatewayListen{":8080", ":9090", ":9443"}) || f.Gateway.InternalAddr != "gateway:9090" || f.Gateway.InstanceAddr != "" || f.Gateway.DaemonReleaseVersion != "" {
		t.Errorf("gateway = %+v", f.Gateway)
	}
	if f.Runtime.Listen != (ServiceListen{":8080", ":9090"}) || f.Runtime.InternalAddr != "runtime:9090" || len(f.Runtime.ProviderBlockedCIDRs) != 0 {
		t.Errorf("runtime = %+v", f.Runtime)
	}
	if f.Models.Listen != ":4000" || f.Models.ShutdownSeconds != 20 || len(f.Models.Providers) != 0 || len(f.Sandbox.Providers) != 0 {
		t.Errorf("models = %+v, sandbox = %+v", f.Models, f.Sandbox)
	}

	providers := edit(t, hosted,
		set("models.providers[1]", map[string]any{"name": "openai", "protocols": []any{"openai"}, "api_key": "k"}),
		del("models.catalog"), set("models.providers[2]", map[string]any{"name": "gateway", "protocols": []any{"openai", "anthropic"}, "api_key": "k", "base_url": "http://10.0.0.7:4000"}),
		del("sandbox.providers[0].domain"), del("sandbox.providers[0].idle_sleep_seconds"), del("sandbox.providers[0].default"),
		del("sandbox.providers[1].endpoint"),
	)
	f, ps = Parse([]byte(providers), hostedRoles)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	if p := f.Models.Providers; p[0].BaseURL != "https://api.anthropic.com" || p[1].BaseURL != "https://api.openai.com" ||
		p[2].BaseURL != "http://10.0.0.7:4000" || !slices.Equal(p[2].Protocols, []string{ProtocolOpenAI, ProtocolAnthropic}) {
		t.Errorf("providers = %+v", p)
	}
	e, ib := f.Sandbox.Providers[0], f.Sandbox.Providers[1]
	if e.Domain != "e2b.app" || e.Endpoint != "" || e.IdleSleepSeconds != 600 || e.Default || ib.Endpoint != "https://api.instabox.sh" || ib.Domain != "" {
		t.Errorf("sandbox defaults = %+v %+v", e, ib)
	}

	s, ps := Parse([]byte(starter), RoleServer)
	if ps != nil {
		t.Fatalf("starter problems:\n%v", ps)
	}
	if l := s.Sandbox.Providers[0]; l.Kind != SandboxLocal || l.IdleSleepSeconds != 0 {
		t.Errorf("the starter's local instance = %+v, want the kind's idle sleep, never", l)
	}
	if s.Server.Listen != (ServerListen{"127.0.0.1:8080", "127.0.0.1:9443"}) {
		t.Errorf("server.listen = %+v", s.Server.Listen)
	}
	noServer := edit(t, starter, del("server"))
	s, ps = Parse([]byte(noServer), RoleServer)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	if s.Server.Listen != (ServerListen{"127.0.0.1:8080", "127.0.0.1:9443"}) {
		t.Errorf("default server.listen = %+v", s.Server.Listen)
	}
	for _, p := range slices.Concat(f.Sandbox.Providers, s.Sandbox.Providers) {
		if want := sandboxkind.DefaultIdleSleepSeconds(string(p.Kind)); p.IdleSleepSeconds != want {
			t.Errorf("idle_sleep_seconds of a deployment's %s = %d, of a project's %d", p.Kind, p.IdleSleepSeconds, want)
		}
	}
	if s.API != (API{}) || s.Gateway.Listen != (GatewayListen{}) || s.Gateway.InternalAddr != "" || s.Runtime.InternalAddr != "" || s.Models.Listen != "" || s.Models.ShutdownSeconds != 0 {
		t.Errorf("paddock server's file has hosted listeners: %+v %+v %+v %+v", s.API, s.Gateway, s.Runtime, s.Models)
	}
}

func TestServerFile(t *testing.T) {
	f, ps := Parse([]byte(starter), RoleServer)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	if f.Database.Embedded.Port != 25432 || f.Database.Embedded.Password.Value() != "pg-SECRET" || f.Database.URL.Set() {
		t.Errorf("database = %+v", f.Database)
	}
	if !slices.Equal(f.Sandbox.Providers, []SandboxProvider{{Name: "local", Kind: SandboxLocal, Default: true}}) {
		t.Errorf("sandbox = %+v", f.Sandbox)
	}
	want := []string{"no deployment model is bound in models.catalog, so agents can only use the models of project providers"}
	if got := f.Warnings(RoleServer); !slices.Equal(got, want) {
		t.Errorf("the starter file's warnings = %q", got)
	}
	remote, ps := Parse([]byte(edit(t, starter,
		set("sandbox.providers[1]", map[string]any{"name": "cloud", "kind": "e2b", "api_key": "e2b-SECRET", "image": "tmpl"}),
		set("runtime.daemon_releases_url", "https://releases.example.com/paddockd"))), RoleServer)
	if ps != nil {
		t.Fatalf("problems:\n%v", ps)
	}
	want = append(want,
		"gateway.public_addr is a loopback address, 127.0.0.1:9443, so sandboxes of the remote instance cloud cannot reach the deployment",
		"models.public_url is a loopback address, http://127.0.0.1:8080/models, so sandboxes of the remote instance cloud cannot reach the deployment")
	if got := remote.Warnings(RoleServer); !slices.Equal(got, want) {
		t.Errorf("warnings with a remote instance = %q", got)
	}
	if got := f.Warnings(RoleGateway); len(got) != 0 {
		t.Errorf("gateway warnings = %q", got)
	}
	h, _ := Parse([]byte(hosted), hostedRoles)
	if got := h.Warnings(hostedRoles); len(got) != 0 {
		t.Errorf("hosted warnings = %q", got)
	}
}

type problemCase struct {
	name   string
	base   string
	roles  Role
	ops    []op
	want   []string
	schema bool
}

func TestProblems(t *testing.T) {
	originMsg := "must be an absolute http or https URL of a host and an optional path, not ending in /v1"
	cases := []problemCase{
		{name: "gateway needs no token key", roles: RoleGateway, ops: []op{del("sandbox"), del("keys.token")}},
		{name: "api with its own auth plugin", roles: RoleAPI, ops: []op{del("sandbox"), del("keys.deployment_secret")}},
		{name: "missing required keys", roles: RoleRuntime, ops: []op{del("gateway.public_addr"), del("keys.runtime"), del("deployment.name")},
			want: []string{"deployment.name: required", "keys.runtime: required", "gateway.public_addr: required"}},
		{name: "every role's keys", roles: RoleGateway, base: "", want: []string{"database.url: required", "deployment.public_url: required", "keys.runtime: required, or keys.runtime_public"}},
		{name: "gateway with the runtime's public keys", base: gatewayFile, roles: RoleGateway, ops: []op{del("sandbox")}},
		{name: "gateway without runtime keys", roles: RoleGateway, ops: []op{del("sandbox"), del("keys.runtime")}, want: []string{"keys.runtime: required, or keys.runtime_public"}},
		{name: "runtime needs the seeds", roles: RoleRuntime, ops: []op{del("keys.runtime"), set("keys.runtime_public", []any{pubOf(3)})}, want: []string{"keys.runtime: required"}},
		{name: "model endpoint with the runtime's public keys", base: gatewayFile, roles: RoleModels, ops: []op{del("sandbox")}},
		{name: "model endpoint without runtime keys", roles: RoleModels, ops: []op{del("sandbox"), del("keys.runtime")}, want: []string{"keys.runtime: required, or keys.runtime_public"}},
		{name: "both runtime key forms", roles: RoleGateway, ops: []op{del("sandbox"), set("keys.runtime_public", []any{pubOf(3)})},
			want: []string{"keys.runtime_public: keys.runtime and keys.runtime_public are both set; set keys.runtime where the runtime signs, or keys.runtime_public where a service only verifies, not both"}},
		{name: "public key length", roles: RoleGateway, ops: []op{del("sandbox"), del("keys.runtime"), set("keys.runtime_public", []any{b64(5)[:40]})},
			want: []string{"keys.runtime_public[0]: must be 32 bytes in standard base64"}, schema: true},
		{name: "default auth plugin needs the secret", roles: RoleAPI | RoleDefaultAuthPlugin, ops: []op{del("sandbox"), del("keys.deployment_secret")},
			want: []string{"keys.deployment_secret: required"}},
		{name: "gateway needs no name", roles: RoleGateway, ops: []op{del("sandbox"), del("deployment.name")}},
		{name: "misspelled key", roles: RoleGateway, ops: []op{del("sandbox"), set("keys.tokn", []any{tokenSeed})}, want: []string{"keys.tokn: unknown key"}, schema: true},
		{name: "unknown section", ops: []op{set("logging", map[string]any{"level": "info"})}, want: []string{"logging: unknown key"}, schema: true},
		{name: "provider model list", ops: []op{set("models.providers[1].models", []any{"gpt-5.5"})},
			want: []string{"models.providers[1].models: unknown key"}, schema: true},
		{name: "model id with a slash", ops: []op{set("models.catalog", map[string]any{"anthropic/claude": map[string]any{}})},
			want: []string{"models.catalog.anthropic/claude: must be a model id, without / or spaces"}, schema: true},
		{name: "unknown effort between two", ops: []op{set("models.catalog", map[string]any{"m": map[string]any{"efforts": []any{"high", "huge", "low"}}})},
			want: []string{"models.catalog.m.efforts[1]: must be one of none, minimal, low, medium, high, xhigh, max"}, schema: true},
		{name: "duplicate model provider name", ops: []op{del("models.catalog"), set("models.providers[1].name", "anthropic")},
			want: []string{"models.providers[1].name: anthropic is also the name of models.providers[0]"}},
		{name: "bad provider name", ops: []op{del("models.catalog"), set("models.providers[0].name", "Anthropic")},
			want: []string{"models.providers[0].name: must be 1 to 32 of a-z, 0-9 and -"}, schema: true},
		{name: "unknown model provider protocol", ops: []op{set("models.providers[1].protocols", []any{"openai", "gemini"})},
			want: []string{"models.providers[1].protocols[1]: must be one of anthropic, openai"}, schema: true},
		{name: "no model provider protocol", ops: []op{set("models.providers[1].protocols", []any{})},
			want: []string{"models.providers[1].protocols: must not be empty"}, schema: true},
		{name: "model provider protocol twice", ops: []op{set("models.providers[1].protocols", []any{"openai", "openai"})},
			want: []string{"models.providers[1].protocols: entries 0 and 1 are the same"}, schema: true},
		{name: "two protocols without an address", ops: []op{set("models.providers[0].protocols", []any{"openai", "anthropic"})},
			want: []string{"models.providers[0].base_url: required"}, schema: true},
		{name: "model provider kind", ops: []op{set("models.providers[1].kind", "openai")},
			want: []string{"models.providers[1].kind: unknown key"}, schema: true},
		{name: "public url ends in /v1", ops: []op{set("deployment.public_url", "https://api.example.com/v1/")}, want: []string{"deployment.public_url: " + originMsg}, schema: true},
		{name: "public url is relative", ops: []op{set("models.public_url", "/models")}, want: []string{"models.public_url: " + originMsg}, schema: true},
		{name: "public url with credentials", ops: []op{set("deployment.public_url", "https://user:pw@api.example.com")}, want: []string{"deployment.public_url: " + originMsg}, schema: true},
		{name: "public url with a query", ops: []op{set("deployment.public_url", "https://api.example.com?a=1")}, want: []string{"deployment.public_url: " + originMsg}, schema: true},
		{name: "base url ends in /v1", ops: []op{set("models.providers[1].base_url", "https://llm.example.com/v1")}, want: []string{"models.providers[1].base_url: " + originMsg}, schema: true},
		{name: "public url with a bad port", ops: []op{set("deployment.public_url", "https://api.example.com:99999")}, want: []string{"deployment.public_url: " + originMsg}},
		{name: "releases url", ops: []op{set("runtime.daemon_releases_url", "releases.example.com")}, want: []string{"runtime.daemon_releases_url: must be an absolute http or https URL"}, schema: true},
		{name: "instabox endpoint must be https", ops: []op{set("sandbox.providers[1].endpoint", "http://ibox.example.com")},
			want: []string{"sandbox.providers[1].endpoint: must be an absolute https URL"}, schema: true},
		{name: "host:port without a port", ops: []op{set("gateway.public_addr", "gateway.example.com")}, want: []string{"gateway.public_addr: must be host:port, with a port from 1 to 65535"}, schema: true},
		{name: "host:port out of range", ops: []op{set("runtime.internal_addr", "runtime:70000")}, want: []string{"runtime.internal_addr: must be host:port, with a port from 1 to 65535"}, schema: true},
		{name: "host:port without a host", ops: []op{set("gateway.public_addr", ":443")}, want: []string{"gateway.public_addr: must be host:port, with a port from 1 to 65535"}, schema: true},
		{name: "short model shutdown", ops: []op{set("models.shutdown_seconds", 2)}},
		{name: "model shutdown below range", ops: []op{set("models.shutdown_seconds", 1)}, want: []string{"models.shutdown_seconds: must be a whole number from 2 to 86400"}, schema: true},
		{name: "model shutdown overflow", ops: []op{set("models.shutdown_seconds", int64(9223372037))}, want: []string{"models.shutdown_seconds: must be a whole number from 2 to 86400"}, schema: true},
		{name: "server: standalone model shutdown", base: starter, roles: RoleServer, ops: []op{set("models.shutdown_seconds", 20)}, want: []string{"models.shutdown_seconds: not used by paddock server, which listens on server.listen"}},
		{name: "listen address", ops: []op{set("api.listen.http", "8080")}, want: []string{"api.listen.http: must be [host]:port, with a port from 1 to 65535"}, schema: true},
		{name: "listen address port 0", ops: []op{set("gateway.listen.daemon", ":0")}, want: []string{"gateway.listen.daemon: must be [host]:port, with a port from 1 to 65535"}, schema: true},
		{name: "listen on an IPv6 host", ops: []op{set("api.listen.http", "[::1]:8080"), set("gateway.public_addr", "[2001:db8::1]:443")}},
		{name: "CIDR prefix too long", ops: []op{set("runtime.provider_blocked_cidrs[1]", "10.0.0.0/33")}, want: []string{"runtime.provider_blocked_cidrs[1]: must be a CIDR, such as 10.0.0.0/8"}},
		{name: "CIDR shape", ops: []op{set("runtime.provider_blocked_cidrs[0]", "localhost")}, want: []string{"runtime.provider_blocked_cidrs[0]: must be a CIDR, such as 10.0.0.0/8"}, schema: true},
		{name: "seed length", ops: []op{set("keys.runtime[0]", base64.StdEncoding.EncodeToString(make([]byte, 31)))}, want: []string{"keys.runtime[0]: must be 32 bytes in standard base64"}, schema: true},
		{name: "empty key list", ops: []op{set("keys.token", []any{})}, want: []string{"keys.token: must not be empty"}, schema: true},
		{name: "encryption key", ops: []op{set("keys.encryption", "short")}, want: []string{"keys.encryption: must be 32 bytes in standard base64"}, schema: true},
		{name: "deployment secret length", ops: []op{set("keys.deployment_secret", "too-short")}, want: []string{"keys.deployment_secret: must be at least 32 characters"}, schema: true},
		{name: "log level", ops: []op{set("deployment.log_level", "verbose")}, want: []string{"deployment.log_level: must be one of debug, info, warn, error"}, schema: true},
		{name: "deployment name", ops: []op{set("deployment.name", "Prod")},
			want: []string{"deployment.name: must be a label: a lowercase letter, then lowercase letters, digits and -, at most 63 characters"}, schema: true},
		{name: "version is a string", ops: []op{set("gateway.daemon_release_version", 0.2)}, want: []string{"gateway.daemon_release_version: must be a version, of letters, digits, ., + and -"}, schema: true},
		{name: "version is no path", ops: []op{set("gateway.daemon_release_version", "../x")}, want: []string{"gateway.daemon_release_version: must be a version, of letters, digits, ., + and -"}, schema: true},
		{name: "version is no directory", ops: []op{set("gateway.daemon_release_version", "..")}, want: []string{"gateway.daemon_release_version: must be a version, of letters, digits, ., + and -"}, schema: true},
		{name: "type of a section", ops: []op{set("api", "api:9090")}, want: []string{"api: must be a mapping"}, schema: true},
		{name: "database url", ops: []op{set("database.url", "mysql://db")}, want: []string{"database.url: must be a PostgreSQL URL, postgres://…"}, schema: true},
		{name: "release version needs the releases url", ops: []op{del("runtime.daemon_releases_url"), set("sandbox.providers", []any{})},
			want: []string{"runtime.daemon_releases_url: required"}, schema: true},
		{name: "releases url without a runtime section", roles: RoleGateway, ops: []op{del("sandbox"), del("runtime")},
			want: []string{"runtime.daemon_releases_url: required"}, schema: true},
		{name: "remote instance needs the releases url", ops: []op{del("runtime.daemon_releases_url"), del("gateway.daemon_release_version")},
			want: []string{"runtime.daemon_releases_url: required"}, schema: true},
		{name: "local instance in a hosted file", ops: []op{set("sandbox.providers[2]", map[string]any{"name": "box", "kind": "local"})},
			want: []string{"sandbox.providers[2].kind: local is only run by paddock server"}},
		{name: "api with a sandbox section", roles: RoleAPI | RoleDefaultAuthPlugin, want: []string{sandboxRefused}},
		{name: "api of its own plugin with a sandbox section", roles: RoleAPI, want: []string{sandboxRefused}},
		{name: "gateway with a sandbox section", roles: RoleGateway, want: []string{sandboxRefused}},
		{name: "model endpoint with a sandbox section", roles: RoleModels, want: []string{sandboxRefused}},
		{name: "runtime with a sandbox section", roles: RoleRuntime},
		{name: "api with a local default", roles: RoleAPI | RoleDefaultAuthPlugin, ops: []op{set("sandbox.providers", []any{map[string]any{"name": "local", "kind": "local", "default": true}})},
			want: []string{sandboxRefused, "sandbox.providers[0].kind: local is only run by paddock server"}},
		{name: "runtime with a local instance", roles: RoleRuntime, ops: []op{set("sandbox.providers[2]", map[string]any{"name": "box", "kind": "local"})},
			want: []string{"sandbox.providers[2].kind: local is only run by paddock server"}},
		{name: "api and runtime with a local instance", roles: RoleAPI | RoleRuntime, ops: []op{set("sandbox.providers[2]", map[string]any{"name": "box", "kind": "local"})},
			want: []string{"sandbox.providers[2].kind: local is only run by paddock server"}},
		{name: "ssh instance", ops: []op{set("sandbox.providers[0].kind", "ssh")},
			want: []string{"sandbox.providers[0].kind: ssh is a project instance only: an SSH instance is one machine for one agent"}, schema: true},
		{name: "two defaults", ops: []op{set("sandbox.providers[1].default", true)},
			want: []string{"sandbox.providers[1].default: only one instance may be the default, and sandbox.providers[0] already is"}},
		{name: "duplicate instance name", ops: []op{set("sandbox.providers[1].name", "e2b")},
			want: []string{"sandbox.providers[1].name: e2b is also the name of sandbox.providers[0]"}},
		{name: "idle sleep below the range", ops: []op{set("sandbox.providers[0].idle_sleep_seconds", 100)},
			want: []string{"sandbox.providers[0].idle_sleep_seconds: must be 0 for never, or 300 to 86400"}, schema: true},
		{name: "idle sleep above the range", ops: []op{set("sandbox.providers[0].idle_sleep_seconds", 90000)},
			want: []string{"sandbox.providers[0].idle_sleep_seconds: must be 0 for never, or 300 to 86400"}, schema: true},
		{name: "idle sleep bounds", ops: []op{set("sandbox.providers[0].idle_sleep_seconds", 300), set("sandbox.providers[1].idle_sleep_seconds", 86400)}},
		{name: "field of another kind", ops: []op{set("sandbox.providers[0].endpoint", "https://x.example.com")},
			want: []string{"sandbox.providers[0].endpoint: not a field of kind e2b"}, schema: true},
		{name: "instance needs its image", ops: []op{del("sandbox.providers[0].image")}, want: []string{"sandbox.providers[0].image: required"}, schema: true},
		{name: "instance kind's unknown field", ops: []op{set("sandbox.providers[0].template", "x")}, want: []string{"sandbox.providers[0].template: unknown key"}, schema: true},
		{name: "server section in a hosted file", ops: []op{set("server.listen.http", ":8080")}, want: []string{"server: only paddock server reads it"}},
		{name: "embedded database in a hosted file", ops: []op{set("database.embedded.port", 5432)}, want: []string{"database.embedded: only paddock server reads it"}},
		{name: "hosted database url", roles: RoleModels, ops: []op{del("sandbox"), del("database.url")}, want: []string{"database.url: required"}},
		{name: "server: a service's listeners", base: starter, roles: RoleServer, ops: []op{set("api.listen.http", ":8080"), set("runtime.internal_addr", "runtime:9090"), set("models.listen", ":4000")},
			want: []string{"api.listen: not used by paddock server, which listens on server.listen", "runtime.internal_addr: not used by paddock server, which listens on server.listen", "models.listen: not used by paddock server, which listens on server.listen"}},
		{name: "server: no database", base: starter, roles: RoleServer, ops: []op{del("database")},
			want: []string{"database.embedded.password: required when database.url is not set", "database.embedded.port: required when database.url is not set"}},
		{name: "server: a local default", base: starter, roles: RoleServer},
		{name: "server: an external database", base: starter, roles: RoleServer, ops: []op{del("database.embedded"), set("database.url", "postgres://db/paddock")}},
		{name: "server: both databases", base: starter, roles: RoleServer, ops: []op{set("database.url", "postgres://db/paddock")},
			want: []string{"database.embedded: database.url and database.embedded are both set; set database.url for an external PostgreSQL or database.embedded for the embedded one, not both"}},
		{name: "server: needs every role's keys", base: starter, roles: RoleServer, ops: []op{del("keys")},
			want: []string{"keys.deployment_secret: required", "keys.encryption: required", "keys.runtime: required", "keys.token: required"}},
		{name: "every problem at once", roles: RoleRuntime, ops: []op{set("deployment.log_level", "loud"), del("gateway.public_addr"), set("database.url", "mysql://db"), set("models.providers[1].models", []any{"claude-opus-5-5"})},
			want: []string{
				"database.url: must be a PostgreSQL URL, postgres://…",
				"deployment.log_level: must be one of debug, info, warn, error",
				"gateway.public_addr: required",
				"models.providers[1].models: unknown key",
			}, schema: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := hosted
			if c.base != "" || strings.HasPrefix(c.name, "every role") {
				base = c.base
			}
			roles := c.roles
			if roles == 0 {
				roles = hostedRoles
			}
			data := base
			if len(c.ops) > 0 {
				data = edit(t, base, c.ops...)
			}
			_, ps := Parse([]byte(data), roles)
			var got []string
			for _, p := range ps {
				got = append(got, p.String())
			}
			want := c.want
			if !strings.HasPrefix(c.name, "every problem") {
				sort.Strings(got)
				want = slices.Clone(want)
				sort.Strings(want)
			}
			if !slices.Equal(got, want) {
				t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if accepts := schemaAccepts(t, data); accepts == c.schema {
				t.Errorf("the schema alone accepts the file: %v; want it to reject it: %v", accepts, c.schema)
			}
		})
	}
}

func TestYAMLProblems(t *testing.T) {
	for _, c := range []struct{ name, data, want string }{
		{"syntax", "deployment: [\n", "line 1: did not find expected node content"},
		{"duplicate key", "deployment:\n  name: a\n  name: b\n", "deployment.name: appears more than once"},
		{"two documents", "deployment: {}\n---\ndeployment: {}\n", "line 2: the file holds more than one YAML document"},
		{"alias", "a: &x 1\nb: *x\n", "line 2: anchors and aliases are not supported"},
		{"merge key", "deployment: &d\n  name: a\nserver:\n  <<: *d\n", "line 4: merge keys are not supported"},
		{"a list", "- deployment\n", "must be a mapping"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, ps := Parse([]byte(c.data), RoleGateway)
			if ps.Error() != c.want {
				t.Errorf("problems = %v, want %q", ps, c.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, mode := range []os.FileMode{0o600, 0o640, 0o440, 0o400} {
		p := write(fmt.Sprintf("ok-%o.yaml", mode), hosted, mode)
		if _, err := Load(p, hostedRoles); err != nil {
			t.Errorf("mode %04o: %v", mode, err)
		}
	}
	p := write("open.yaml", edit(t, hosted, del("gateway.public_addr")), 0o644)
	_, err := Load(p, hostedRoles)
	want := p + ":\nthe file's mode 0644 grants access to others; it holds secrets, so make it 0600, or 0440 for a group\ngateway.public_addr: required"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml"), hostedRoles); err == nil || !strings.Contains(err.Error(), "missing.yaml:\ncannot read the file: no such file or directory") {
		t.Errorf("missing file: %v", err)
	}
}

func TestSecretsNeverPrint(t *testing.T) {
	f, ps := Parse([]byte(hosted), hostedRoles)
	if ps != nil {
		t.Fatal(ps)
	}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("config", "file", f, "keys", f.Keys, "e2b", f.Sandbox.Providers[0])
	for _, out := range []string{fmt.Sprintf("%v %+v %#v", f, *f, *f), fmt.Sprintf("%+v", f.Sandbox.Providers), logged.String()} {
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Errorf("%q printed in %s", s, out)
			}
		}
	}
	_, ps = Parse([]byte(edit(t, hosted, set("keys.encryption", "SECRET-but-malformed"))), hostedRoles)
	if strings.Contains(ps.Error(), "SECRET") {
		t.Errorf("a problem prints a secret: %v", ps)
	}
}

func TestSchemaMatchesTypes(t *testing.T) {
	schemaPaths := map[string]bool{}
	var walk func(prefix string, s map[string]any)
	walk = func(prefix string, s map[string]any) {
		s = resolve(schemaDoc().(map[string]any), s)
		props, _ := s["properties"].(map[string]any)
		branches, _ := s["allOf"].([]any)
		for _, b := range branches {
			then, _ := b.(map[string]any)["then"].(map[string]any)
			tp, _ := then["properties"].(map[string]any)
			for k := range tp {
				if props[k] == nil && prefix != "" {
					t.Errorf("%s.%s is only in a conditional branch", prefix, k)
				}
			}
		}
		if entries, ok := s["additionalProperties"].(map[string]any); ok && s["propertyNames"] != nil {
			schemaPaths[prefix+"[].id"] = true
			walk(prefix+"[]", entries)
			return
		}
		if items, ok := s["items"].(map[string]any); ok && s["type"] == "array" {
			if it := resolve(schemaDoc().(map[string]any), items); it["type"] == "object" {
				walk(prefix+"[]", it)
				return
			}
		}
		if len(props) == 0 {
			schemaPaths[prefix] = true
			return
		}
		for k, v := range props {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			walk(p, v.(map[string]any))
		}
	}
	walk("", schemaDoc().(map[string]any))

	typePaths := map[string]bool{}
	leaf := map[reflect.Type]bool{
		reflect.TypeOf(Secret{}): true, reflect.TypeOf(KeyList{}): true, reflect.TypeOf(PublicKeyList{}): true, reflect.TypeOf(EncryptionKey{}): true, reflect.TypeOf(netip.Prefix{}): true,
	}
	var walkType func(prefix string, typ reflect.Type)
	walkType = func(prefix string, typ reflect.Type) {
		if typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.Struct && !leaf[typ.Elem()] {
			walkType(prefix+"[]", typ.Elem())
			return
		}
		if typ.Kind() != reflect.Struct || leaf[typ] {
			typePaths[prefix] = true
			return
		}
		for i := range typ.NumField() {
			fld := typ.Field(i)
			tag := strings.Split(fld.Tag.Get("json"), ",")[0]
			if tag == "" || tag == "-" {
				continue
			}
			p := tag
			if prefix != "" {
				p = prefix + "." + tag
			}
			walkType(p, fld.Type)
		}
	}
	walkType("", reflect.TypeOf(File{}))

	for p := range schemaPaths {
		if !typePaths[p] {
			t.Errorf("the schema has %s, the Go types do not", p)
		}
	}
	for p := range typePaths {
		if !schemaPaths[p] {
			t.Errorf("the Go types have %s, the schema does not", p)
		}
	}

	var hostedValue, starterValue any
	_ = yaml.Unmarshal([]byte(hosted), &hostedValue)
	_ = yaml.Unmarshal([]byte(starter), &starterValue)
	fixturePaths := map[string]bool{}
	var collectPaths func(prefix string, v any)
	collectPaths = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if prefix == "models.catalog" {
				for _, e := range x {
					fixturePaths[prefix+"[].id"] = true
					collectPaths(prefix+"[]", e)
				}
				return
			}
			for k, e := range x {
				p := k
				if prefix != "" {
					p = prefix + "." + k
				}
				collectPaths(p, e)
			}
		case []any:
			for _, e := range x {
				if _, ok := e.(map[string]any); ok {
					collectPaths(prefix+"[]", e)
				} else {
					fixturePaths[prefix] = true
				}
			}
		default:
			fixturePaths[prefix] = true
		}
	}
	collectPaths("", hostedValue)
	collectPaths("", starterValue)
	var gatewayValue any
	_ = yaml.Unmarshal([]byte(gatewayFile), &gatewayValue)
	collectPaths("", gatewayValue)
	for p := range schemaPaths {
		if !fixturePaths[p] {
			t.Errorf("no fixture sets %s", p)
		}
	}
	if !schemaAccepts(t, hosted) || !schemaAccepts(t, starter) || !schemaAccepts(t, gatewayFile) {
		t.Error("the schema refuses a valid fixture")
	}
}
