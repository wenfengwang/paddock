// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"context"
	"net/http"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

// Caller is who sent a request: an identity of the deployment, or the holder of a client token.
type Caller struct {
	Identity authz.Identity
	Token    *signedtoken.Claims
	Actor    *corev1.Actor
}

// Target is what a path names. Access completes it: a session's agent, an agent's project.
type Target struct {
	Project, Agent, Session string
	// Agents are those of the project that a list is narrowed to.
	Agents []string
}

// Access decides who calls and what a call may reach.
type Access interface {
	// Authenticate names the caller by what the headers say.
	Authenticate(ctx context.Context, c *Call, h http.Header) error
	// Authorize refuses what the caller may not do with the target.
	Authorize(ctx context.Context, c *Call) error
}

// TokenReaches checks what the holder of a client token may do with the target of the call, once that is complete.
func (c *Call) TokenReaches() error {
	t, grant := c.Token, c.method.options.GetGrant()
	another := t.Session != "" && c.Session != "" && t.Session != c.Session
	switch {
	case !t.Covers(c.Project, c.Agent), another && c.method.verb == http.MethodGet:
		return c.NotFound()
	case another:
		return apierror.Forbidden("a token narrowed to a session writes only to it")
	case grant == "*":
		return nil
	case t.Session != "" && c.Session == "", !t.Allows(grant):
		return apierror.Forbidden("this needs a token of the agent with the %s grant", grant)
	}
	return nil
}

// NotFound is the answer for an agent or a session that is not there, or that the caller may not see.
func (c *Call) NotFound() error {
	if c.Session != "" {
		return apierror.NotFound("no session %s", c.Session)
	}
	return apierror.NotFound("no agent %s", c.Agent)
}
