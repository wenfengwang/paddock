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

func Problems(ctx context.Context, q registry.Querier, deployment modelcatalog.Deployment, project string,
	models []string) ([]string, error) {
	catalog, err := available(ctx, q, deployment, project)
	if err != nil {
		return nil, err
	}
	var problems []string
	for i, m := range models {
		if !slices.Contains(catalog, m) && !slices.Contains(models[:i], m) {
			problems = append(problems, unavailable(m, catalog))
		}
	}
	return problems, nil
}

func available(ctx context.Context, q registry.Querier, deployment modelcatalog.Deployment,
	project string) ([]string, error) {
	var names []string
	for _, p := range deployment.Providers() {
		names = append(names, p.Models...)
	}
	providers, _, err := modelproviders.Providers.List(ctx, q, project, "", 0)
	if err != nil {
		return nil, err
	}
	for _, p := range providers {
		for _, m := range p.GetModels() {
			names = append(names, modelproviders.Qualified(p.GetName(), m.GetId()))
		}
	}
	return names, nil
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
