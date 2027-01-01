// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	hostedRunner = regexp.MustCompile(`^(ubuntu-\d+\.\d+(-arm)?|macos-\d+)$`)
	pinnedAction = regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
)

func workflowFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("the workflows: %v, %v", files, err)
	}
	return files
}

func TestEveryJobRunsOnAGitHubHostedRunner(t *testing.T) {
	for _, f := range workflowFiles(t) {
		name := filepath.Base(f)
		for id, job := range readWorkflow(t, name).Jobs {
			if job.Uses == "" && !hostedRunner.MatchString(job.RunsOn) {
				t.Errorf("%s runs %s on %q; a pull request from a fork must reach only GitHub-hosted runners", name, id, job.RunsOn)
			}
			if job.Uses != "" && !strings.HasPrefix(job.Uses, "./") {
				t.Errorf("%s takes the job %s from %s", name, id, job.Uses)
			}
		}
	}
}

func TestActionsFromOutsideGitHubArePinnedToACommit(t *testing.T) {
	uses := map[string][]workflowStep{}
	for _, f := range workflowFiles(t) {
		for _, job := range readWorkflow(t, filepath.Base(f)).Jobs {
			uses[f] = append(uses[f], job.Steps...)
		}
	}
	actions, err := filepath.Glob(filepath.Join("..", ".github", "actions", "*", "action.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range actions {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var action struct {
			Runs struct{ Steps []workflowStep }
		}
		if err := yaml.Unmarshal(b, &action); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		uses[f] = action.Runs.Steps
	}
	for f, steps := range uses {
		for _, s := range steps {
			if s.Uses == "" || strings.HasPrefix(s.Uses, "./") || strings.HasPrefix(s.Uses, "actions/") {
				continue
			}
			if !pinnedAction.MatchString(s.Uses) {
				t.Errorf("%s uses %s, which is not pinned to a commit", f, s.Uses)
			}
		}
	}
}

func TestPullRequestTargetRunsNoCodeOfThePullRequest(t *testing.T) {
	for _, f := range workflowFiles(t) {
		name := filepath.Base(f)
		w := readWorkflow(t, name)
		on, err := yaml.Marshal(&w.On)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(on), "pull_request_target") {
			continue
		}
		for id, job := range w.Jobs {
			if job.Uses != "" {
				t.Errorf("%s calls %s in %s", name, job.Uses, id)
			}
			for _, s := range job.Steps {
				if s.Run != "" || strings.HasPrefix(s.Uses, "./") || strings.HasPrefix(s.Uses, "actions/checkout@") {
					t.Errorf("%s has the step %q%q in %s; it holds a token that writes, so it checks out and runs nothing", name, s.Uses, s.Run, id)
				}
			}
		}
	}
}
