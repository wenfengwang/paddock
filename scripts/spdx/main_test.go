// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLicenseFor(t *testing.T) {
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{"sdk/go/paddock/client.go", apache, true},
		{"sdk/js/packages/server/src/index.ts", apache, true},
		{"agentsdk/agent.go", apache, true},
		{"agentsdk/proto/paddock/core/v1/event.pb.go", apache, true},
		{"api/proto/paddock/core/v1/event.proto", apache, true},
		{"api/proto/paddock/options.proto", apache, true},
		{"harness/host.go", apache, true},
		{"harness/core/service_test.go", apache, true},
		{"examples/quickstart/main.go", apache, true},
		{"cmd/paddock/main.go", server, true},
		{"internal/apisvc/server.go", server, true},
		{"scripts/gen.sh", server, true},
		{"e2e/e2e_test.go", server, true},
		{"harness_versions.go", server, true},
		{"api/proto/paddock/public/v1/api.proto", server, true},
		{"README.md", "", false},
		{"go.mod", "", false},
		{"internal/apisvc/migrations/0001_tables.sql", "", false},
		{"design/spec/261-core-model.md", "", false},
		{"internal/proto/paddock/public/v1/api.pb.go", "", false},
		{"sdk/js/packages/wire/src/gen/openapi.ts", "", false},
		{"agentsdk/internal/claudeadapter/testdata/a/b.js", "", false},
	}
	for _, c := range cases {
		got, ok := licenseFor(c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("licenseFor(%q) = %q, %v; want %q, %v", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestApply(t *testing.T) {
	cases := []struct {
		name, path, id, in, want string
	}{
		{"go", "a.go", apache, "package a\n", "// SPDX-License-Identifier: Apache-2.0\n\npackage a\n"},
		{"go build tag", "a.go", server, "//go:build e2e\n\npackage a\n", "// SPDX-License-Identifier: AGPL-3.0-only\n\n//go:build e2e\n\npackage a\n"},
		{"ts", "a.ts", apache, "export {};\n", "// SPDX-License-Identifier: Apache-2.0\n\nexport {};\n"},
		{"python", "a.py", apache, "import os\n", "# SPDX-License-Identifier: Apache-2.0\n\nimport os\n"},
		{"shebang", "a.sh", server, "#!/usr/bin/env bash\nset -e\n", "#!/usr/bin/env bash\n# SPDX-License-Identifier: AGPL-3.0-only\n\nset -e\n"},
		{"node shebang", "a.mjs", apache, "#!/usr/bin/env node\nimport x from \"x\";\n", "#!/usr/bin/env node\n// SPDX-License-Identifier: Apache-2.0\n\nimport x from \"x\";\n"},
		{"present", "a.go", apache, "// SPDX-License-Identifier: Apache-2.0\n\npackage a\n", "// SPDX-License-Identifier: Apache-2.0\n\npackage a\n"},
		{"wrong", "a.go", apache, "// SPDX-License-Identifier: MIT\n\npackage a\n", "// SPDX-License-Identifier: Apache-2.0\n\npackage a\n"},
		{"wrong after shebang", "a.py", server, "#!/usr/bin/env python3\n# SPDX-License-Identifier: Apache-2.0\n\nx = 1\n", "#!/usr/bin/env python3\n# SPDX-License-Identifier: AGPL-3.0-only\n\nx = 1\n"},
		{"empty", "a.py", apache, "", "# SPDX-License-Identifier: Apache-2.0\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := string(apply([]byte(c.in), c.path, c.id))
			if got != c.want {
				t.Errorf("apply = %q, want %q", got, c.want)
			}
			if again := string(apply([]byte(got), c.path, c.id)); again != got {
				t.Errorf("apply is not idempotent: %q", again)
			}
		})
	}
}

func TestRunChecksAndFixes(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	write := func(path, content string) {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sdk/a.go", "package a\n")
	write("internal/b.go", "// SPDX-License-Identifier: AGPL-3.0-only\n\npackage b\n")
	write("README.md", "# x\n")

	var out strings.Builder
	bad, err := run(dir, true, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 1 || bad[0] != "sdk/a.go" {
		t.Fatalf("check = %v, want [sdk/a.go]", bad)
	}
	if _, err := run(dir, false, &out); err != nil {
		t.Fatal(err)
	}
	bad, err = run(dir, true, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 0 {
		t.Fatalf("check after fix = %v, want none", bad)
	}
	got, err := os.ReadFile(filepath.Join(dir, "sdk/a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "// SPDX-License-Identifier: Apache-2.0\n") {
		t.Fatalf("sdk/a.go = %q", got)
	}
}
