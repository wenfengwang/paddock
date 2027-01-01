// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const secret = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"

func TestDefaultPluginSecret(t *testing.T) {
	for _, s := range []string{"", strings.Repeat("a", MinSecretLen-1)} {
		if _, err := DefaultPlugin(s); err == nil {
			t.Errorf("DefaultPlugin(%d characters) accepted", len(s))
		}
	}
	if _, err := DefaultPlugin(strings.Repeat("a", MinSecretLen)); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultAuthenticate(t *testing.T) {
	ctx := context.Background()
	p, err := DefaultPlugin(secret)
	if err != nil {
		t.Fatal(err)
	}
	id, err := p.Authenticate(ctx, secret)
	if err != nil || id != (Identity{ID: "deployment", Name: "deployment"}) {
		t.Fatalf("Authenticate(secret) = %+v, %v", id, err)
	}
	other, _ := DefaultPlugin(strings.Repeat("z", 43))
	for _, c := range []string{"", secret[:len(secret)-1], secret + "x", secret[:len(secret)-1] + "H", strings.Repeat("z", 43)} {
		if _, err := p.Authenticate(ctx, c); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("Authenticate(%q) = %v, want ErrUnauthenticated", c, err)
		}
	}
	if _, err := other.Authenticate(ctx, secret); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("another deployment's secret = %v", err)
	}
}

func TestDefaultAllow(t *testing.T) {
	ctx := context.Background()
	p, _ := DefaultPlugin(secret)
	if len(Actions) != 19 {
		t.Fatalf("371 section 3.4 has 19 actions, Actions has %d", len(Actions))
	}
	for _, a := range Actions {
		for _, project := range []string{"prj_p", "prj_other", ""} {
			for _, author := range []string{"", "usr_1"} {
				got, reason, err := p.Allow(ctx, Request{Identity: deployment, Action: a, Project: project, Agent: "agt_1", Author: author})
				if err != nil || !got || reason != "" {
					t.Errorf("Allow(%s, in %q, author %q) = %v, %q, %v; want true", a, project, author, got, reason, err)
				}
			}
		}
	}
	for _, d := range []map[string]string{
		{"provider": "builtin", "scope": "deployment", "model": "claude-haiku-5-5", "mode": ""},
		{"provider": "my-openai", "scope": "project", "model": "gpt-5.5", "mode": "fast"},
	} {
		if ok, _, err := p.Allow(ctx, Request{Action: ModelsUse, Project: "prj_p", Agent: "agt_1", Details: d}); !ok || err != nil {
			t.Errorf("models.use with %v = %v, %v", d, ok, err)
		}
	}
	if ok, _, err := p.Allow(ctx, Request{Action: SandboxesRun, Project: "prj_p", Agent: "agt_1",
		Details: map[string]string{"provider": "builtin", "scope": "deployment", "vcpus": "2", "memoryGiB": "4"}}); !ok || err != nil {
		t.Errorf("sandboxes.run = %v, %v", ok, err)
	}
	for _, a := range []Action{"", "agents.everything", "projects.read", "keys.manage"} {
		if ok, _, err := p.Allow(ctx, Request{Identity: deployment, Action: a, Project: "prj_p"}); ok || err != nil {
			t.Errorf("the unknown action %q = %v, %v", a, ok, err)
		}
	}
}

func TestDefaultProjects(t *testing.T) {
	p, _ := DefaultPlugin(secret)
	if got, err := p.Projects(context.Background(), deployment); err != nil || !got.All {
		t.Errorf("the deployment reaches %+v, %v", got, err)
	}
}

func TestCheckIdentity(t *testing.T) {
	for _, id := range []Identity{{ID: "a"}, {ID: strings.Repeat("a", 255), Name: strings.Repeat("é", 200)}} {
		if err := CheckIdentity(id); err != nil {
			t.Errorf("CheckIdentity(%d bytes, %d-byte name) = %v", len(id.ID), len(id.Name), err)
		}
	}
	for _, id := range []Identity{{}, {ID: strings.Repeat("a", 256)}, {ID: "a", Name: strings.Repeat("n", 201)}} {
		if err := CheckIdentity(id); err == nil {
			t.Errorf("CheckIdentity(%d bytes, %d-byte name) accepted", len(id.ID), len(id.Name))
		}
	}
}
