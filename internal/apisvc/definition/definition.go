// SPDX-License-Identifier: AGPL-3.0-only

package definition

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
)

const maxNamed = 20

// Problems says which of the models the harness cannot run, or, without a
// harness, which no provider offers.
func Problems(ctx context.Context, q registry.Querier, deployment modelcatalog.Deployment, project, harness string,
	models []string) ([]string, error) {
	served, err := available(ctx, q, deployment, project)
	if err != nil {
		return nil, err
	}
	var usable []string
	for _, m := range served {
		if harness == "" || modelcatalog.Protocol(harness, m.protocols) != "" {
			usable = append(usable, m.name)
		}
	}
	var problems []string
	for i, name := range models {
		if slices.Contains(usable, name) || slices.Contains(models[:i], name) {
			continue
		}
		if at := slices.IndexFunc(served, func(m model) bool { return m.name == name }); at >= 0 {
			problems = append(problems, fmt.Sprintf("%s cannot run on %s: its provider serves only %s", name, harness, strings.Join(served[at].protocols, ", ")))
		} else {
			problems = append(problems, unavailable(name, usable))
		}
	}
	return problems, nil
}

type model struct {
	name      string
	protocols []string
}

func available(ctx context.Context, q registry.Querier, deployment modelcatalog.Deployment,
	project string) ([]model, error) {
	var served []model
	for _, p := range deployment.Providers() {
		for _, id := range p.Models {
			served = append(served, model{id, p.Protocols})
		}
	}
	providers, _, err := modelproviders.Providers.List(ctx, q, project, "", 0)
	if err != nil {
		return nil, err
	}
	for _, p := range providers {
		for _, m := range p.GetModels() {
			served = append(served, model{modelproviders.Qualified(p.GetName(), m.GetId()), p.GetProtocols()})
		}
	}
	return served, nil
}

func unavailable(model string, catalog []string) string {
	if len(catalog) == 0 {
		return fmt.Sprintf("model %q is not available to this agent, and no other is: the developer has to add a model provider, in models.providers of the deployment's file or with paddock model-providers create.", model)
	}
	names, more := closest(model, catalog), ""
	if n := len(names) - maxNamed; n > 0 {
		names, more = names[:maxNamed], fmt.Sprintf(", and %d more", n)
	}
	return fmt.Sprintf("model %q is not available to this agent. Models: %s%s", model, strings.Join(names, ", "), more)
}

func closest(model string, catalog []string) []string {
	want := pairs(model)
	shared := make(map[string]int, len(catalog))
	for _, m := range catalog {
		for p, n := range pairs(m) {
			shared[m] += min(n, want[p])
		}
	}
	return slices.SortedStableFunc(slices.Values(catalog), func(a, b string) int {
		return cmp.Or(cmp.Compare(shared[b], shared[a]), cmp.Compare(len(a), len(b)))
	})
}

func pairs(s string) map[string]int {
	s = strings.ToLower(s)
	out := map[string]int{}
	for i := range max(len(s)-1, 0) {
		out[s[i:i+2]]++
	}
	return out
}
