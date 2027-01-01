// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"text/tabwriter"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

// Check tries each protocol of the deployment's providers on a model bound to
// it, and fails if one does not work.
func Check(ctx context.Context, m config.Models, out io.Writer) error {
	bound := map[string]string{}
	for _, p := range modelcatalog.FromFile(m).Providers() {
		bound[p.Name] = p.Models[0]
	}
	transport, results := vendors.DeploymentTransport(), make([][]vendors.Result, len(m.Providers))
	var running sync.WaitGroup
	for i, p := range m.Providers {
		if model := bound[p.Name]; model != "" {
			running.Go(func() { results[i] = vendors.Try(ctx, transport, vendors.Deployed(p), model) })
		}
	}
	running.Wait()
	var failed error
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "PROVIDER\tPROTOCOL\tMODEL\tRESULT")
	for i, p := range m.Providers {
		if results[i] == nil {
			fmt.Fprintf(table, "%s\t-\t-\tnot checked: models.catalog binds no model to it\n", p.Name)
		}
		for _, r := range results[i] {
			said := "ok"
			if r.Fault != nil {
				said, failed = r.Fault.Step+": "+r.Fault.Text, errors.New("a model provider does not work")
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", p.Name, r.Protocol, bound[p.Name], said)
		}
	}
	return cmp.Or(table.Flush(), failed)
}
