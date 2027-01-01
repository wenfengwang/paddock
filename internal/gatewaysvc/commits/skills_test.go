// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

// skills is what a response made in a transaction says of the skills of a version.
func (e *env) skills(v *directory.Version) (string, error) {
	var b strings.Builder
	err := pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error {
		c, err := directory.Config(e.ctx, tx, v)
		for _, skill := range c.GetSkills() {
			for _, path := range slices.Sorted(maps.Keys(skill.Files)) {
				_, text, _ := strings.Cut(string(skill.Files[path]), "\n---\n")
				fmt.Fprintf(&b, "%s/%s=%q ", skill.Name, path, text)
			}
		}
		return err
	})
	return b.String(), err
}

func TestAVersionHasTheFilesOfItsSkills(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	skill := func(name, text string) string {
		return "---\nname: " + name + "\ndescription: What to do.\n---\n" + text
	}
	first := e.develop("Two skills", files{
		"paddock.yaml":            "instructions: AGENTS.md\nconfig:\n  skills:\n    - {name: release, path: skills/release}\n    - {name: triage, path: shared/triage}\n",
		"skills/release/SKILL.md": skill("release", "1"), "shared/triage/SKILL.md": skill("triage", "a"), "shared/triage/how/sort.md": "\n---\nb"})
	has := func(e *env, v *directory.Version, release string) {
		t.Helper()
		want := fmt.Sprintf(`release/SKILL.md=%q triage/SKILL.md="a" triage/how/sort.md="b" `, release)
		if got, err := e.skills(v); err != nil || got != want {
			t.Errorf("the skills are %s, want %s: %v", got, want, err)
		}
	}
	stored := func(want int) {
		t.Helper()
		if n := e.count(`SELECT count(*) FROM gw_agent_skills WHERE agent_id = $1`, e.agent); n != want {
			t.Errorf("%d skills are stored, want %d", n, want)
		}
	}
	has(e, first, "1")
	has(e, e.develop("Notes", files{"notes.md": "a\n"}), "1")
	stored(2)

	second := e.develop("Release twice", files{"skills/release/SKILL.md": skill("release", "2")})
	has(e, second, "2")
	has(e, first, "1")
	stored(3)
	fork := e.fork()
	has(fork, fork.live(), "2")

	for i := range 9 {
		e.develop("Release more", files{"skills/release/SKILL.md": skill("release", fmt.Sprint("more ", i))})
	}
	has(e, e.live(), "more 8")
	stored(10)
	if got, err := e.skills(first); !errors.Is(err, directory.ErrStale) {
		t.Errorf("a version from long ago has %s: %v", got, err)
	}
	has(e, e.develop("As it was", files{"skills/release/SKILL.md": skill("release", "1")}), "1")
}
