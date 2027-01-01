// SPDX-License-Identifier: AGPL-3.0-only

// Package inboxtest makes versions live in the tests of what the inbox does with them.
package inboxtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// Webhook is what the daemon finds when it loads a plain function.
func Webhook(name, digest string) *linkv1.LoadedEntry {
	file := "inbox/" + name + ".ts"
	return &linkv1.LoadedEntry{Name: name, File: file, Digest: digest, Inputs: []string{file}}
}

func Schedule(name, digest string, sc *linkv1.EntrySchedule) *linkv1.LoadedEntry {
	l := Webhook(name, digest)
	l.Schedule = sc
	return l
}

// Change is the nth commit of an agent, after which its paddock.yaml lists what was loaded.
func Change(agentID string, n int, loaded ...*linkv1.LoadedEntry) inbox.Change {
	c := inbox.Change{AgentID: agentID, Commit: fmt.Sprintf("%040x", n), Entries: map[string]string{}, Loaded: &linkv1.LoadedEntries{Entries: loaded}}
	for _, l := range loaded {
		c.Entries[l.GetName()] = l.GetFile()
	}
	return c
}

func Commit(t testing.TB, store *eventstore.Store, svc *inbox.Service, now time.Time, c inbox.Change) *inbox.Plan {
	t.Helper()
	p, err := TryCommit(t.Context(), store, svc, now, c)
	if err != nil {
		t.Fatalf("make %s live: %v", c.Commit, err)
	}
	return p
}

// TryCommit makes c live at now as the gateway's directory does, in one attempt.
func TryCommit(ctx context.Context, store *eventstore.Store, svc *inbox.Service, now time.Time, c inbox.Change) (p *inbox.Plan, err error) {
	accepted := &corev1.Event{Id: ids.New("evt"), OccurredAt: corejson.FormatTime(now), Actor: &corev1.Actor{Kind: "agent"},
		Data: &corev1.EventData{Data: &corev1.EventData_AgentCommitAccepted{AgentCommitAccepted: &corev1.AgentCommitAcceptedData{
			Commit: c.Commit, Message: "Change", Author: &corev1.CommitAuthor{Kind: "agent"}}}}}
	c.Actor, c.Cause = accepted.Actor, &accepted.Id
	err = store.Log(c.AgentID).Change(ctx, func(tx *eventstore.Tx) error {
		if p, err = svc.Plan(ctx, tx, c); err != nil {
			return err
		}
		if len(p.Problems) > 0 {
			return fmt.Errorf("the commit was refused: %q", p.Problems)
		}
		if err := tx.Append(ctx, append([]*corev1.Event{accepted}, p.Events...)...); err != nil {
			return err
		}
		live, err := directory.Live(ctx, tx, c.AgentID)
		if err != nil {
			return err
		}
		d := live.Definition
		d.Inbox = c.Entries
		if _, err := directorytest.Commit(ctx, tx, c.AgentID, c.Commit, d); err != nil {
			return err
		}
		return p.Apply(tx)
	})
	return p, err
}
