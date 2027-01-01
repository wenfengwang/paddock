// SPDX-License-Identifier: AGPL-3.0-only

package modelcatalog

import (
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

func TestLookup(t *testing.T) {
	f, ps := config.Parse([]byte("models:\n  catalog: "+Starter()), 0)
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	d := FromFile(f.Models)
	if len(d.Providers()) != 0 {
		t.Fatal("starter offers deployment models")
	}
	const (
		three = "low medium high"
		four  = three + " xhigh"
		five  = four + " max"
		fast  = "standard fast"
		ultra = fast + " ultrafast"
	)
	for _, c := range []struct {
		id                             string
		window, input, output          int64
		efforts, defaultEffort, speeds string
	}{
		{"claude-opus-5-5", 1_000_000, 0, 128_000, five, "medium", fast},
		{"claude-sonnet-5-5", 1_000_000, 0, 128_000, five, "high", "standard"},
		{"claude-haiku-5-5", 1_000_000, 0, 128_000, five, "medium", "standard"},
		{"claude-fable-5-2", 1_000_000, 0, 128_000, five, "high", fast},
		{"gpt-6.3-astra", 1_050_000, 922_000, 128_000, five, "", fast},
		{"gpt-6.2-astra", 1_050_000, 922_000, 128_000, five, "", ultra},
		{"gpt-6.2-sol", 1_050_000, 922_000, 128_000, five, "", ultra},
		{"gpt-6.1-sol", 1_050_000, 922_000, 128_000, five, "medium", ultra},
		{"gpt-6.1-terra", 1_050_000, 922_000, 128_000, "none " + five, "medium", fast},
		{"gpt-5.5", 1_050_000, 0, 128_000, "none " + four, "medium", fast},
		{"gemini-4-carbon", 1_048_576, 0, 65_536, three, "medium", "standard"},
		{"gemini-4-hydrogen", 1_048_576, 0, 65_536, four, "high", "standard"},
		{"gemini-4-neon", 1_048_576, 0, 65_536, four, "high", "standard"},
		{"gemini-helium", 1_048_576, 0, 65_536, "minimal " + four, "high", "standard"},
	} {
		m, ok := d.Lookup(c.id)
		if !ok || m.ContextWindow != c.window || m.MaxInputTokens != c.input || m.MaxOutputTokens != c.output ||
			strings.Join(m.Efforts, " ") != c.efforts || m.DefaultEffort != c.defaultEffort || strings.Join(m.Speeds, " ") != c.speeds {
			t.Errorf("Lookup(%s) = %+v, %v, want %+v", c.id, m, ok, c)
		}
	}
	for _, id := range []string{"mybyok/gpt-5.5", "claude-opus", "gemini-4-argon", ""} {
		if _, ok := d.Lookup(id); ok {
			t.Errorf("Lookup(%q) found an entry", id)
		}
	}
}

func TestWhatAHarnessRuns(t *testing.T) {
	const a, o = config.ProtocolAnthropic, config.ProtocolOpenAI
	for _, c := range []struct {
		served    []string
		harnesses string
		pi        string
	}{
		{[]string{a}, "claude-code pi", a},
		{[]string{o}, "codex pi native", o},
		{[]string{a, o}, "claude-code codex pi native", a},
		{[]string{o, a}, "claude-code codex pi native", o},
		{nil, "", ""},
	} {
		if got := strings.Join(Harnesses(c.served), " "); got != c.harnesses {
			t.Errorf("%v: harnesses %q, want %q", c.served, got, c.harnesses)
		}
		if got := Protocol("pi", c.served); got != c.pi {
			t.Errorf("%v: pi uses %q, want %q", c.served, got, c.pi)
		}
	}
	if got := Protocol("claude-code", []string{o, a}); got != a {
		t.Errorf("claude-code uses %q", got)
	}
	if got := Protocol("vim", []string{o, a}); got != "" {
		t.Errorf("an unknown harness uses %q", got)
	}
}

func TestDeployment(t *testing.T) {
	f := config.Models{
		Providers: []config.ModelProvider{{Name: "corp", Protocols: []string{config.ProtocolAnthropic}}, {Name: "oa", Protocols: []string{config.ProtocolOpenAI}}},
		Catalog:   []config.Model{{ID: "claude-opus-5-5", Provider: "corp", Efforts: []string{"low"}}, {ID: "house-model", Provider: "corp"}, {ID: "gpt-5.5", Provider: "oa"}},
	}
	d := FromFile(f)
	f.Catalog[0].Efforts[0] = "high"
	d.Providers()[0].Models[0] = "wrong"
	m, _ := d.Lookup("claude-opus-5-5")
	m.Efforts[0] = "high"
	if got, _ := d.Lookup(m.ID); got.Efforts[0] != "low" || d.Providers()[0].Models[0] != m.ID {
		t.Fatal("mutable catalog")
	}
	if p, ok := d.Route("house-model"); !ok || p != "corp" {
		t.Fatalf("Provider(house-model) = %+v, %v", p, ok)
	}
	if p, ok := d.Route("gpt-5.5"); !ok || p != "oa" {
		t.Fatalf("Provider(gpt-5.5) = %+v, %v", p, ok)
	}
	if _, ok := d.Route("claude-sonnet-5-5"); ok {
		t.Fatal("Provider found a model no provider lists")
	}
	if len(d.Providers()) != 2 {
		t.Fatal("Providers")
	}
	if _, ok := (Deployment{}).Route("gpt-5.5"); ok {
		t.Fatal("the empty deployment offers a model")
	}
	if len(FromFile(config.Models{}).Providers()) != 0 {
		t.Fatal("a file without models.providers lists deployment providers")
	}
}
