// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// checkListed asks about the files that the commit adds. What was loaded has
// what the inbox entries import.
func checkListed(t *directory.Tree, d *agentdir.Definition, changes []directory.Change, loaded *linkv1.LoadedEntries) ([]string, error) {
	var added []string
	for _, c := range changes {
		if c.Added {
			added = append(added, c.Path)
		}
	}
	if loaded == nil {
		return agentdir.Unlisted(t, d, added, nil)
	}
	imports := map[string][]string{}
	for _, e := range loaded.Entries {
		imports[d.Inbox[e.Name]] = e.Inputs
	}
	return agentdir.Unlisted(t, d, added, imports)
}

func (s *Service) ask(ctx context.Context, agentID string, was, is *linkv1.Definition) (*svcv1.CheckDefinitionResponse, error) {
	a, b := question(was), question(is)
	if proto.Equal(a, b) || proto.Equal(b, &svcv1.CheckDefinitionRequest{}) {
		return nil, nil
	}
	b.AgentId = agentID
	answer, err := s.opts.Api.CheckDefinition(ctx, b)
	if err != nil {
		// Without %w: the api's status is not this commit's, and a push would
		// take InvalidArgument for a decision.
		return nil, fmt.Errorf("commits: ask the api about the definition: %v", err)
	}
	return answer, nil
}

func question(d *linkv1.Definition) *svcv1.CheckDefinitionRequest {
	r := &svcv1.CheckDefinitionRequest{}
	for _, m := range []*string{d.Config.Model, d.Config.SmallModel} {
		if m != nil {
			r.Models = append(r.Models, *m)
		}
	}
	if len(r.Models) > 0 {
		r.Harness = d.Harness
	}
	for _, s := range d.Secrets {
		r.Secrets = append(r.Secrets, s.Name)
	}
	return r
}
