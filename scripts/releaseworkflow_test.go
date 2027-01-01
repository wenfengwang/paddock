// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflow struct {
	On          yaml.Node
	Concurrency struct{ Group string }
	Permissions map[string]string
	Jobs        map[string]workflowJob
}

type workflowJob struct {
	If          string
	RunsOn      string `yaml:"runs-on"`
	Needs       oneOrMore
	Uses        string
	Permissions map[string]string
	Steps       []workflowStep
}

type workflowStep struct{ Uses, Run string }

type oneOrMore []string

func (o *oneOrMore) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*o = oneOrMore{n.Value}
		return nil
	}
	return n.Decode((*[]string)(o))
}

func readWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return w
}

var aTest = regexp.MustCompile(`\b(go|pnpm|npm)\b.*\b(test|vet|lint)\b`)

func TestAReleasePublishesOnlyAfterEverythingThatCanFail(t *testing.T) {
	release := readWorkflow(t, "release.yml")
	var gates, publishers []string
	for name, job := range release.Jobs {
		if job.If == "github.event_name == 'push'" {
			publishers = append(publishers, name)
		} else {
			gates = append(gates, name)
		}
	}
	slices.Sort(gates)
	slices.Sort(publishers)
	if len(publishers) != 4 {
		t.Fatalf("release.yml publishes with %v, want the Go modules, the CLI, the npm packages and the images", publishers)
	}
	if !slices.ContainsFunc(gates, func(g string) bool { return release.Jobs[g].Uses == "./.github/workflows/ci.yml" }) {
		t.Errorf("ci.yml is none of the gates %v of release.yml", gates)
	}
	for _, name := range publishers {
		job := release.Jobs[name]
		for _, gate := range gates {
			if !slices.Contains(job.Needs, gate) {
				t.Errorf("%s publishes without waiting for %s", name, gate)
			}
		}
		called := filepath.Base(job.Uses)
		for _, j := range readWorkflow(t, called).Jobs {
			for _, step := range j.Steps {
				for _, line := range strings.Split(step.Run, "\n") {
					if aTest.MatchString(line) {
						t.Errorf("%s runs %q while the other parts of the release are being published", called, strings.TrimSpace(line))
					}
				}
			}
		}
	}
}

func TestAReleaseGrantsWhatItsWorkflowsAskFor(t *testing.T) {
	rank := map[string]int{"": 0, "none": 0, "read": 1, "write": 2}
	release := readWorkflow(t, "release.yml")
	for name, job := range release.Jobs {
		if job.Uses == "" {
			continue
		}
		granted := job.Permissions
		if granted == nil {
			granted = release.Permissions
		}
		called := readWorkflow(t, filepath.Base(job.Uses))
		asked := []map[string]string{called.Permissions}
		for _, j := range called.Jobs {
			asked = append(asked, j.Permissions)
		}
		for _, permissions := range asked {
			for scope, level := range permissions {
				if rank[level] > rank[granted[scope]] {
					t.Errorf("%s asks for %s: %s, and release.yml grants its job %s %q: GitHub refuses to start the release", filepath.Base(job.Uses), scope, level, name, granted[scope])
				}
			}
		}
	}
}
