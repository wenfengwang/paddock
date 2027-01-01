// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const realTail = "_01m93zzzzzzzzzzzzzzzzzzzzz"

func TestInternalNames(t *testing.T) {
	project := "paddock-" + "staging-123456"
	for _, c := range []struct {
		line     string
		testdata bool
		want     []string
	}{
		{"gcloud --project " + project, false, []string{project}},
		{"gcloud --project " + project, true, []string{project}},
		{"the images paddock-sandbox and paddock-e2e-ssh-1", false, nil},
		{`{"id":"agt` + realTail + `"}`, false, []string{"agt" + realTail}},
		{`{"id":"agt` + realTail + `"}`, true, nil},
		{"agt_01h455vb4pex5vsknk084sn02q ses_01jd7b4m2c9x8v7b6n5m4k3j2h msg_01JEXAMPLE", false, nil},
	} {
		if got := internalNames(c.line, c.testdata); !slices.Equal(got, c.want) {
			t.Errorf("internalNames(%q, %v) = %q, want %q", c.line, c.testdata, got, c.want)
		}
	}
}

func TestCheckInternalNamesTheLine(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for path, content := range map[string]string{
		"a.md":  "one\nses" + realTail + "\n",
		"b.bin": "\x00ses" + realTail,
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	n, err := checkInternal(dir, &out)
	if err != nil || n != 1 || out.String() != "a.md:2: ses"+realTail+"\n" {
		t.Fatalf("checkInternal = %d, %v, printed %q", n, err, out.String())
	}
}
