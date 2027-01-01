// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.paddockai.dev/paddock"
)

var usageCommands = []command{
	{"usage [--session SESSION|--agent AGENT] [--from TIME] [--to TIME] [--bucket hour|day] [--group FIELD]... [--project PROJECT] [--json]",
		"Prints what paddock measured: a session's usage as Claude Code's /usage does, an agent's totals with its sandbox\n" +
			"time, or, with neither, the project's usage per bucket, days in UTC. TIME is RFC 3339. --group splits the project's usage by\n" +
			"agent, session, provider, model or mode.", remote, usage},
}

func usage(c *call) error {
	query := paddock.ProjectUsageQuery{UsageQuery: paddock.UsageQuery{Bucket: c.value("bucket")}}
	query.From, _ = time.Parse(time.RFC3339Nano, c.value("from"))
	query.To, _ = time.Parse(time.RFC3339Nano, c.value("to"))
	for _, field := range c.all("group") {
		query.Group = append(query.Group, paddock.UsageGroup(field))
	}
	session, agent, ofProject := c.value("session"), c.value("agent"), query.Bucket != "" || len(query.Group) > 0
	switch {
	case session != "" && agent != "":
		return usageError("--session and --agent are exclusive")
	case session != "" && (ofProject || !query.From.IsZero() || !query.To.IsZero()):
		return usageError("a session's usage takes no --from, --to, --bucket or --group")
	case agent != "" && ofProject:
		return usageError("an agent's usage takes no --bucket or --group")
	case session != "":
		return sessionUsage(c, c.Session(session))
	case agent != "":
		query.Group = byModel
		u, err := c.Agent(agent).Usage(c.ctx, query.UsageQuery)
		return report(c, u, err, func(c *call, u *paddock.UsageRows) { c.printSummary(u, nil) })
	case c.in == nil:
		return errNoProject
	}
	query.Bucket = cmp.Or(query.Bucket, "day")
	u, err := c.in.Usage(c.ctx, query)
	return report(c, u, err, func(c *call, u *paddock.UsageRows) { c.printProjectUsage(u, query.Group) })
}

var byModel = []paddock.UsageGroup{paddock.UsageGroupProvider, paddock.UsageGroupModel, paddock.UsageGroupMode}

func sessionUsage(c *call, session *paddock.SessionHandle) error {
	u, err := session.Usage(c.ctx, paddock.UsageQuery{Group: byModel})
	if err != nil {
		return err
	}
	if c.json {
		return c.printJSON(u)
	}
	s, err := session.Get(c.ctx)
	if err != nil {
		return err
	}
	created, err := time.Parse(time.RFC3339Nano, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("the session's createdAt %q: %w", s.CreatedAt, err)
	}
	c.printSummary(u, [][2]string{
		{"Session age", clock(time.Since(created))},
		{"Turns", fmt.Sprintf("%d (%s)", s.Summary.Turns, clock(time.Duration(s.Summary.TurnsDurationMs)*time.Millisecond))},
	})
	return nil
}

// printSummary prints rows that are split byModel, and what they come to.
func (a *app) printSummary(u *paddock.UsageRows, extra [][2]string) {
	var sandboxes, models [][2]string
	var requests, ms, in, cached int64
	for _, r := range u.Rows {
		if r.Model == nil {
			sandboxes = append(sandboxes, [2]string{"Sandbox " + *r.Provider, fmt.Sprintf("%s (%.1f vCPU-hours, %.1f GiB-hours)",
				clock(time.Duration(r.Seconds*float64(time.Second))), r.VcpuSeconds/3600, r.GibSeconds/3600)})
			continue
		}
		requests, ms, in, cached = requests+r.Requests, ms+r.DurationMs, in+r.Usage.InputTokens, cached+r.Usage.CacheReadTokens
		label := *r.Model
		if *r.Scope != paddock.UsageRowScopeDeployment {
			label = *r.Provider + "/" + label
		}
		if r.Mode != nil {
			label += " (" + *r.Mode + ")"
		}
		models = append(models, [2]string{"  " + label, fmt.Sprintf("%s input, %s output, %s cache read, %s cache write",
			tokens(r.Usage.InputTokens), tokens(r.Usage.OutputTokens), tokens(r.Usage.CacheReadTokens), tokens(r.Usage.CacheWriteTokens))})
	}
	share := 100 * float64(cached) / float64(max(in+cached, 1))
	a.fields(slices.Concat([][2]string{{"Model time", clock(time.Duration(ms) * time.Millisecond)}}, extra, sandboxes,
		[][2]string{{"Usage by model", ""}}, models,
		[][2]string{{"Prompt cache", fmt.Sprintf("%d requests · %.0f%% of input tokens from cache", requests, share)}}))
}

// printProjectUsage prints the model calls, then the sandbox time, which only an agent and a provider split.
func (a *app) printProjectUsage(u *paddock.UsageRows, group []paddock.UsageGroup) {
	var calls, runs []paddock.UsageRow
	for _, r := range u.Rows {
		if r.Requests > 0 {
			calls = append(calls, r)
		}
		if r.Seconds > 0 {
			runs = append(runs, r)
		}
	}
	if len(calls) > 0 {
		a.usageTable(calls, group, "INPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tREQUESTS", func(r paddock.UsageRow) []string {
			return []string{tokens(r.Usage.InputTokens), tokens(r.Usage.OutputTokens), tokens(r.Usage.CacheReadTokens), tokens(r.Usage.CacheWriteTokens), fmt.Sprint(r.Requests)}
		})
	}
	if len(calls) > 0 && len(runs) > 0 {
		fmt.Fprintln(a.stdout)
	}
	if len(runs) > 0 {
		group = slices.DeleteFunc(slices.Clone(group), func(g paddock.UsageGroup) bool {
			return g != paddock.UsageGroupAgent && g != paddock.UsageGroupProvider
		})
		a.usageTable(runs, group, "SANDBOX TIME\tVCPU-HOURS\tGIB-HOURS", func(r paddock.UsageRow) []string {
			return []string{clock(time.Duration(r.Seconds * float64(time.Second))), fmt.Sprintf("%.1f", r.VcpuSeconds/3600), fmt.Sprintf("%.1f", r.GibSeconds/3600)}
		})
	}
	if len(calls)+len(runs) == 0 {
		fmt.Fprintln(a.stdout, "No usage in the period.")
	}
}

func (a *app) usageTable(rows []paddock.UsageRow, group []paddock.UsageGroup, sums string, cells func(paddock.UsageRow) []string) {
	header := []string{"START"}
	for _, g := range group {
		header = append(header, strings.ToUpper(string(g)))
	}
	out := make([][]string, len(rows))
	for i, r := range rows {
		provider := r.Provider
		if r.Scope != nil && *r.Scope == paddock.UsageRowScopeDeployment {
			provider = new(*provider + " (deployment)")
		}
		of := map[paddock.UsageGroup]*string{paddock.UsageGroupAgent: r.Agent, paddock.UsageGroupSession: r.Session,
			paddock.UsageGroupProvider: provider, paddock.UsageGroupModel: r.Model, paddock.UsageGroupMode: r.Mode}
		out[i] = []string{a.time(*r.Start)}
		for _, g := range group {
			out[i] = append(out[i], orDash(of[g]))
		}
		out[i] = append(out[i], cells(r)...)
	}
	a.table(strings.Join(append(header, sums), "\t"), out)
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func clock(d time.Duration) string {
	s := int64(d.Round(time.Second) / time.Second)
	h, m := s/3600, s/60%60
	s %= 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %02dm %02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}
