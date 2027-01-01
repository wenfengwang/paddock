// SPDX-License-Identifier: AGPL-3.0-only

package catalogtest

import (
	"testing"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

func Models(t testing.TB, providers ...modelcatalog.Provider) config.Models {
	t.Helper()
	f, ps := config.Parse([]byte("models:\n  catalog: "+modelcatalog.Starter()), 0)
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	facts := map[string]config.Model{}
	for _, m := range f.Models.Catalog {
		facts[m.ID] = m
	}
	var out config.Models
	for _, p := range providers {
		out.Providers = append(out.Providers, config.ModelProvider{Name: p.Name, Kind: config.ModelProviderKind(p.Kind)})
		for _, id := range p.Models {
			m := facts[id]
			m.ID, m.Provider = id, p.Name
			out.Catalog = append(out.Catalog, m)
			delete(facts, id)
		}
	}
	for _, m := range f.Models.Catalog {
		if _, ok := facts[m.ID]; ok {
			out.Catalog = append(out.Catalog, m)
		}
	}
	return out
}
