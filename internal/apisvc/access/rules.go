// SPDX-License-Identifier: AGPL-3.0-only

package access

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	"github.com/wenfengwang/paddock/internal/route"
)

// Rules is who may call the public API, here and at the gateway: the auth plugin
// decides on identities, and a client token itself on its holder.
type Rules struct {
	Plugin authz.Plugin
	Tokens signedtoken.Verifier
	Now    func() time.Time
	// Locate completes the target of a call, or says that it is not there.
	Locate func(ctx context.Context, c *route.Call) error
}

func (a Rules) Authenticate(ctx context.Context, c *route.Call, h http.Header) error {
	credential, err := authn.Credential(h)
	if err != nil {
		return err
	}
	if strings.HasPrefix(credential, signedtoken.Prefix) {
		c.Token, err = authn.ClientToken(a.Tokens, credential, a.Now())
	} else {
		c.Identity, err = identity(ctx, a.Plugin, credential)
	}
	if err != nil {
		return err
	}
	c.Actor, err = authn.Author(h)
	switch {
	case err != nil:
		return err
	case c.Token != nil && c.Actor != nil:
		return apierror.Invalid(authn.AuthorHeader, "a client token writes as its own author")
	case c.Token != nil && c.Options().GetGrant() == "" && c.Project != "":
		return apierror.Forbidden("a client token does not reach a project; %s on this route requires a deployment credential",
			c.Options().GetAction())
	case c.Token != nil && c.Options().GetGrant() == "":
		return apierror.Forbidden("this route needs a deployment credential")
	case c.Token != nil:
		c.Actor = &corev1.Actor{Kind: "user", Id: &c.Token.Author.ID, Name: c.Token.Author.Name}
	case c.Actor == nil:
		c.Actor = &corev1.Actor{Kind: "service", Id: &c.Identity.ID}
		if c.Identity.Name != "" {
			c.Actor.Name = &c.Identity.Name
		}
	}
	return nil
}

// Authorize asks for the action of the call's route on what the path names. An
// agent out of the caller's reach is not found rather than forbidden.
func (a Rules) Authorize(ctx context.Context, c *route.Call) error {
	action := authz.Action(c.Options().GetAction())
	switch {
	case action == "":
		return nil
	case c.Agent != "" || c.Session != "":
		if err := a.Locate(ctx, c); err != nil {
			return err
		}
		if c.Token != nil {
			return c.TokenReaches()
		}
		return a.Ask(ctx, c, action, c.Project, c.Agent)
	case len(c.Agents) > signedtoken.MaxAgents:
		return apierror.Invalid("agent", "at most %d agents", signedtoken.MaxAgents)
	case len(c.Agents) == 0:
		if err := a.Ask(ctx, c, action, c.Project, ""); err != nil {
			return err
		}
		return a.Locate(ctx, c)
	}
	for _, id := range c.Agents {
		one := *c
		one.Target = route.Target{Agent: id}
		if err := a.Locate(ctx, &one); err != nil {
			return err
		}
		if one.Project != c.Project {
			return one.NotFound()
		}
		if err := a.Ask(ctx, c, action, c.Project, id); err != nil {
			return err
		}
	}
	return nil
}

// Ask asks the plugin whether the caller may do the action on a project, or on an agent of it. An agent that he may
// not even read is not there for him.
func (a Rules) Ask(ctx context.Context, c *route.Call, action authz.Action, project, agent string) error {
	req := authz.Request{Identity: c.Identity, Action: action, Project: project, Agent: agent}
	if c.Actor.GetKind() == "user" {
		req.Author = c.Actor.GetId()
	}
	may, err := a.allows(ctx, req)
	seen := may || agent == ""
	if err == nil && !seen && action != authz.AgentsRead {
		req.Action = authz.AgentsRead
		seen, err = a.allows(ctx, req)
	}
	switch {
	case err != nil || may:
		return err
	case !seen:
		c := route.Call{Target: route.Target{Agent: agent, Session: c.Session}}
		return c.NotFound()
	}
	return apierror.Forbidden("the credential may not perform %s here", action)
}

func (a Rules) allows(ctx context.Context, req authz.Request) (bool, error) {
	ok, _, err := a.Plugin.Allow(ctx, req)
	if err != nil {
		return false, fmt.Errorf("%w: %w", apierror.AuthorizationUnavailable(), err)
	}
	return ok, nil
}
