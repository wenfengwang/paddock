// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// What the schema's patterns cannot say about a string, by the format that the schema names.
var formats = map[string]func(string) bool{
	"origin-url": func(s string) bool {
		return webURL(s, "http", "https") && !strings.HasSuffix(strings.TrimRight(s, "/"), "/v1")
	},
	"http-url":    func(s string) bool { return webURL(s, "http", "https") },
	"https-url":   func(s string) bool { return webURL(s, "https") },
	"host-port":   func(s string) bool { host, ok := address(s); return ok && host != "" },
	"listen-addr": func(s string) bool { _, ok := address(s); return ok },
	"cidr":        func(s string) bool { _, err := netip.ParsePrefix(s); return err == nil },
}

func webURL(s string, schemes ...string) bool {
	u, err := url.Parse(s)
	return err == nil && slices.Contains(schemes, u.Scheme) && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery &&
		u.Fragment == "" && (u.Port() == "" || validPort(u.Port()))
}

func address(s string) (host string, ok bool) {
	host, port, err := net.SplitHostPort(s)
	return host, err == nil && validPort(port)
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == p
}

var required = map[string]Role{
	"deployment.name":        RoleRuntime,
	"deployment.public_url":  RoleGateway,
	"keys.token":             RoleAPI,
	"keys.runtime":           RoleRuntime,
	"keys.encryption":        RoleAPI | RoleModels,
	"keys.deployment_secret": RoleDefaultAuthPlugin,
	"gateway.public_addr":    RoleRuntime,
	"models.public_url":      RoleRuntime,
}

var hostedOnly = []string{
	"api.listen", "api.internal_addr", "gateway.listen", "gateway.internal_addr", "runtime.listen", "runtime.internal_addr", "models.listen", "models.shutdown_seconds",
}

func check(value any, roles Role, ps *Problems) {
	if _, ok := value.(map[string]any); !ok {
		return
	}
	has := func(path string) bool { return lookup(value, strings.Split(path, ".")...) != nil }
	server, url := roles&RoleServer != 0, has("database.url")
	rules := []struct {
		broken     bool
		path, text string
	}{
		{roles&(RoleGateway|RoleModels) != 0 && roles&RoleRuntime == 0 && !has("keys.runtime") && !has("keys.runtime_public"), "keys.runtime", "required, or keys.runtime_public"},
		{has("keys.runtime") && has("keys.runtime_public"), "keys.runtime_public", "keys.runtime and keys.runtime_public are both set; set keys.runtime where the runtime signs, or keys.runtime_public where a service only verifies, not both"},
		{server && url && has("database.embedded"), "database.embedded", "database.url and database.embedded are both set; set database.url for an external PostgreSQL or database.embedded for the embedded one, not both"},
		{server && !url && !has("database.embedded.port"), "database.embedded.port", "required when database.url is not set"},
		{server && !url && !has("database.embedded.password"), "database.embedded.password", "required when database.url is not set"},
		{!server && has("server"), "server", "only paddock server reads it"},
		{!server && has("database.embedded"), "database.embedded", "only paddock server reads it"},
		{!server && roles != 0 && !url, "database.url", "required"},
		{roles&RoleRuntime == 0 && has("sandbox"), "sandbox", "only the runtime reads it; list sandbox instances in the runtime's file"},
	}
	for _, r := range rules {
		if r.broken {
			ps.add(r.path, "%s", r.text)
		}
	}
	for path, by := range required {
		if roles&by != 0 && !has(path) {
			ps.add(path, "required")
		}
	}
	for _, path := range hostedOnly {
		if server && has(path) {
			ps.add(path, "not used by paddock server, which listens on server.listen")
		}
	}

	models, _ := lookup(value, "models", "providers").([]any)
	for i, p := range models {
		base, _ := lookup(p, "base_url").(string)
		if lookup(p, "kind") == string(ModelGemini) && strings.HasSuffix(strings.TrimRight(base, "/"), "/v1beta") {
			ps.add(fmt.Sprintf("models.providers[%d].base_url", i), "must be the vendor's origin URL, without /v1beta, which paddock adds")
		}
	}
	checkCatalog(lookup(value, "models", "catalog"), checkNames("models.providers", models, ps), ps)

	sandboxes, _ := lookup(value, "sandbox", "providers").([]any)
	checkNames("sandbox.providers", sandboxes, ps)
	isDefault := func(p any) bool { return lookup(p, "default") == true }
	first := slices.IndexFunc(sandboxes, isDefault)
	for i, p := range sandboxes {
		if lookup(p, "kind") == string(SandboxLocal) && !server {
			ps.add(fmt.Sprintf("sandbox.providers[%d].kind", i), "local is only run by paddock server")
		}
		if isDefault(p) && i != first {
			ps.add(fmt.Sprintf("sandbox.providers[%d].default", i), "only one instance may be the default, and sandbox.providers[%d] already is", first)
		}
	}
}

func checkNames(list string, items []any, ps *Problems) map[string]int {
	names := map[string]int{}
	for i, item := range items {
		name, _ := lookup(item, "name").(string)
		if first, taken := names[name]; taken && name != "" {
			ps.add(fmt.Sprintf("%s[%d].name", list, i), "%s is also the name of %s[%d]", name, list, first)
			continue
		}
		names[name] = i
	}
	return names
}

func dropUnused(value any, roles Role) {
	if roles&RoleServer == 0 {
		delete(value.(map[string]any), "server")
		return
	}
	for _, p := range hostedOnly {
		section, key, _ := strings.Cut(p, ".")
		delete(lookup(value, section).(map[string]any), key)
	}
}

const WarningNoModelProvider = "no deployment model is bound in models.catalog, so agents can only use the models of project providers"

// Warnings returns the settings that are valid but leave part of the
// deployment unusable (675 §4.4), for a binary that runs roles. A loopback
// public address is a warning only when a sandbox instance of the file is of
// a remote kind.
func (f *File) Warnings(roles Role) []string {
	if roles&RoleServer != 0 {
		roles = allServerRole
	}
	var out []string
	if roles&(RoleAPI|RoleModels) != 0 && !slices.ContainsFunc(f.Models.Catalog, func(m Model) bool { return m.Provider != "" }) {
		out = append(out, WarningNoModelProvider)
	}
	var remote []string
	for _, p := range f.Sandbox.Providers {
		if p.Kind.Remote() {
			remote = append(remote, p.Name)
		}
	}
	if roles&RoleRuntime == 0 || len(remote) == 0 {
		return out
	}
	for _, a := range [][3]string{{"gateway.public_addr", f.Gateway.PublicAddr, "//" + f.Gateway.PublicAddr}, {"models.public_url", f.Models.PublicURL, f.Models.PublicURL}} {
		if u, err := url.Parse(a[2]); err == nil && loopback(u.Hostname()) {
			out = append(out, fmt.Sprintf("%s is a loopback address, %s, so sandboxes of the remote instance %s cannot reach the deployment", a[0], a[1], strings.Join(remote, ", ")))
		}
	}
	return out
}

func loopback(host string) bool {
	host = strings.ToLower(host)
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || err == nil && ip.Unmap().IsLoopback()
}
