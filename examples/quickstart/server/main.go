// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"go.paddockai.dev/paddock"
)

func main() {
	template := flag.String("template", "quickstart", "the template: name@version, or name for its latest; create it with paddock templates create examples/quickstart/server/agent")
	project := flag.String("project", os.Getenv("PADDOCK_PROJECT"), "the project, prj_...; default PADDOCK_PROJECT")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: server [flags] <message>\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	text := strings.Join(flag.Args(), " ")
	if text == "" || *project == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*project, *template, text); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(project, template, text string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	client, err := paddock.NewClient(paddock.Options{})
	if err != nil {
		return err
	}
	agent, err := client.Project(project).Agents.Create(ctx, paddock.CreateAgentRequest{Template: &template})
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}
	created, err := client.Agent(agent.ID).Sessions.Create(ctx, paddock.CreateSessionRequest{
		Message: &paddock.SessionMessage{Text: text},
	})
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	fmt.Printf("agent %s, session %s\n", agent.ID, created.Session.ID)

	ses := client.Session(created.Session.ID)
	for u, err := range ses.Watch(ctx, paddock.WatchOptions{}) {
		if err != nil {
			return fmt.Errorf("watch: %w", err)
		}
		if done := show(u); done {
			return nil
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		if _, err := ses.Stop(context.Background(), paddock.StopRequest{}); err != nil {
			return fmt.Errorf("stop: %w", err)
		}
		fmt.Println("[stopped]")
	}
	return nil
}

func show(u paddock.ViewUpdate) bool {
	switch {
	case u.Snapshot != nil:
		turns := u.Snapshot.Session.Turns
		for _, t := range turns {
			for _, it := range t.Items {
				showItem(it)
			}
		}
		if n := len(turns); n > 0 && turns[n-1].EndedAt != nil {
			fmt.Printf("[turn %s]\n", turns[n-1].State)
			return true
		}
	case u.Item != nil:
		it := u.Item.Item
		if it.Message == nil || it.Message.Kind != paddock.MessageKindAssistantToolCall || it.State == paddock.ItemStateRunning {
			showItem(it)
		}
	case u.Turn != nil && u.Turn.Turn.ThreadID == "main" && u.Turn.Turn.EndedAt != nil:
		fmt.Printf("[turn %s]\n", u.Turn.Turn.State)
		return true
	}
	return false
}

func showItem(it paddock.Item) {
	if it.Message == nil {
		data, _ := it.DecodeData()
		if raised, ok := data.(*paddock.SessionErrorRaisedData); ok {
			fmt.Printf("[error] %s\n", raised.Message)
		}
		return
	}
	switch it.Message.Kind {
	case paddock.MessageKindAssistantText:
		if it.State == paddock.ItemStateComplete {
			fmt.Println(it.Message.Text)
		}
	case paddock.MessageKindAssistantToolCall:
		fmt.Printf("[tool %s]\n", it.Message.Tool)
	}
}
