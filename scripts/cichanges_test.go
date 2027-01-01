// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var ciJobs = []string{"license", "go", "gen", "images", "sdk-js", "race", "scripts"}

func ciChanges(t *testing.T, files ...string) map[string]bool {
	t.Helper()
	cmd := exec.Command("bash", "ci-changes.sh")
	cmd.Stdin = strings.NewReader(strings.Join(files, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ci-changes.sh: %v\n%s", err, out)
	}
	got := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || (v != "true" && v != "false") {
			t.Fatalf("ci-changes.sh printed %q", line)
		}
		got[k] = v == "true"
	}
	if len(got) != len(ciJobs) {
		t.Fatalf("ci-changes.sh printed %v, want one line per job of %v", got, ciJobs)
	}
	return got
}

func TestCIChangesSelectsJobsByPath(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []string
		want  []string
	}{
		{"docs only", []string{"docs/sessions.mdx", "docs/test/cli_test.go"}, []string{"license"}},
		{"design only", []string{"design/spec/395-sandbox.md"}, []string{"license"}},
		{"core model spec", []string{"design/spec/261-core-model.md"}, []string{"license", "go", "sdk-js"}},
		{"API spec", []string{"design/spec/264-api-and-sdk.md"}, []string{"license", "go"}},
		{"agent directory spec", []string{"design/spec/351-agent-directory.md"}, []string{"license", "go", "sdk-js"}},
		{"other spec", []string{"design/spec/263-server-and-protocol.md"}, []string{"license"}},
		{"JavaScript SDK", []string{"sdk/js/packages/client/src/index.ts"}, []string{"license", "go", "gen", "sdk-js"}},
		{"Go SDK", []string{"sdk/go/paddock/client.go"}, []string{"license", "go", "gen", "images"}},
		{"API contract", []string{"api/openapi/paddock.yaml"}, []string{"license", "go", "gen", "images", "sdk-js"}},
		{"generator", []string{"tools/protoc-gen-paddock/main.go"}, []string{"license", "go", "gen"}},
		{"gen script", []string{"scripts/gen.sh"}, []string{"license", "go", "gen", "scripts"}},
		{"generated proto", []string{"internal/proto/paddock/link/v1/link.pb.go"}, []string{"license", "go", "gen", "images", "sdk-js"}},
		{"generated core types", []string{"agentsdk/proto/paddock/core/v1/event.pb.go"}, []string{"license", "go", "gen", "images", "sdk-js"}},
		{"go.mod", []string{"go.mod"}, []string{"license", "go", "gen", "images", "sdk-js"}},
		{"service code", []string{"internal/gatewaysvc/service.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"public routes", []string{"internal/gatewaysvc/public/events.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"SDK test server", []string{"internal/apitest/sdkserver/server_test.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"daemon", []string{"internal/daemon/loop.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"daemon subpackage", []string{"internal/daemon/link/client.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"event store", []string{"internal/gatewaysvc/eventstore/store.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"projection", []string{"internal/gatewaysvc/projection/turns.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"gateway link", []string{"internal/gatewaysvc/link/server.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"adapter core", []string{"agentsdk/internal/adaptercore/run.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"Codex adapter", []string{"agentsdk/internal/codexadapter/adapter.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"Pi adapter", []string{"agentsdk/internal/piadapter/adapter.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"Native adapter", []string{"agentsdk/internal/nativeadapter/native.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"Harness host", []string{"harness/host.go"}, []string{"license", "go", "gen", "images", "sdk-js", "race"}},
		{"Harness core", []string{"harness/core/service.go"}, []string{"license", "go", "gen", "images", "sdk-js", "race"}},
		{"Harness module", []string{"harness/go.mod"}, []string{"license", "go", "gen", "images", "sdk-js", "race"}},
		{"a package beside a raced one", []string{"internal/gatewaysvc/eventstorex/a.go", "internal/daemonx/b.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"agentsdk outside the adapters", []string{"agentsdk/types/event.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"paddockd", []string{"cmd/paddockd/main.go"}, []string{"license", "go", "images", "sdk-js"}},
		{"migration", []string{"internal/apisvc/migrations/0042_files.sql"}, []string{"license", "go", "images", "sdk-js"}},
		{"Dockerfile", []string{"deploy/paddock/Dockerfile"}, []string{"license", "go", "images"}},
		{"root package", []string{"harness_versions.go"}, []string{"license", "go", "images"}},
		{"harness pins", []string{"harness-versions.json"}, []string{"license", "go", "images"}},
		{"scripts", []string{"scripts/install.sh"}, []string{"license", "go", "scripts"}},
		{"scripts test", []string{"scripts/spdx/main.go"}, []string{"license", "go", "scripts"}},
		{"agentsdk", []string{"agentsdk/internal/claudeadapter/adapter.go"}, []string{"license", "go", "images", "sdk-js", "race"}},
		{"AGENTS file", []string{"AGENTS.md"}, []string{"license", "go"}},
		{"workflow", []string{".github/workflows/ci.yml"}, ciJobs},
		{"mixed", []string{"docs/a.mdx", "design/spec/b.md", "sdk/go/paddock/c.go"}, []string{"license", "go", "gen", "images"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := ciChanges(t, c.files...)
			want := map[string]bool{}
			for _, j := range c.want {
				want[j] = true
			}
			for _, j := range ciJobs {
				if got[j] != want[j] {
					t.Fatalf("%v: %s = %v, want %v (all: %v)", c.files, j, got[j], want[j], got)
				}
			}
		})
	}
}

func TestCIChangesSelectsTheRaceShardByItsPackages(t *testing.T) {
	out, err := exec.Command("bash", "ci-changes.sh", "--race-packages").CombinedOutput()
	if err != nil {
		t.Fatalf("ci-changes.sh --race-packages: %v\n%s", err, out)
	}
	pkgs := strings.Fields(string(out))
	if len(pkgs) == 0 {
		t.Fatal("ci-changes.sh --race-packages printed nothing")
	}
	for _, p := range pkgs {
		if fi, err := os.Stat(filepath.Join("..", p)); err != nil || !fi.IsDir() {
			t.Fatalf("race package %s is not a directory of the repository: %v", p, err)
		}
		if !ciChanges(t, p+"/x_test.go")["race"] {
			t.Fatalf("a change in %s does not select the race shard", p)
		}
		if ciChanges(t, p+".go")["race"] {
			t.Fatalf("%s.go, outside the package, selects the race shard", p)
		}
	}
}

func TestCIChangesRunsEverythingWithAll(t *testing.T) {
	cmd := exec.Command("bash", "ci-changes.sh", "--all")
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ci-changes.sh --all: %v\n%s", err, out)
	}
	for _, j := range ciJobs {
		if !strings.Contains(string(out), j+"=true\n") {
			t.Fatalf("ci-changes.sh --all skips %s:\n%s", j, out)
		}
	}
}

func TestCIChangesRunsEverythingForAnEmptyList(t *testing.T) {
	got := ciChanges(t)
	for _, j := range ciJobs {
		if !got[j] {
			t.Fatalf("an empty change list skips %s: %v", j, got)
		}
	}
}
