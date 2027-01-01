// SPDX-License-Identifier: AGPL-3.0-only

// Package directorytest makes versions live without a repository, for the
// tests of what reads only what a version defines.
package directorytest

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func Migrations() storetest.Migrations {
	return storetest.Migrations{Service: directory.MigrationService, FS: directory.Migrations()}
}

// Create makes d the first version of an agent, in the transaction that creates
// the agent.
func Create(d *linkv1.Definition) func(*eventstore.Tx) error {
	return func(tx *eventstore.Tx) error {
		_, err := Commit(context.Background(), tx, tx.AgentID, rand.Text(), d)
		return err
	}
}

// Accept makes d the agent's live version.
func Accept(t testing.TB, pool *pgxpool.Pool, agentID string, d *linkv1.Definition) *directory.Version {
	t.Helper()
	var v *directory.Version
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) (err error) {
		v, err = Commit(t.Context(), tx, agentID, rand.Text(), d)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Commit makes d the agent's live version, under the id that the name of the
// commit gives.
func Commit(ctx context.Context, tx pgx.Tx, agentID, name string, d *linkv1.Definition) (*directory.Version, error) {
	if len(name) != 40 {
		sum := sha1.Sum([]byte(name))
		name = hex.EncodeToString(sum[:])
	}
	if d.Config == nil {
		d.Config = &corev1.Config{}
	}
	v := &directory.Version{CommitID: name, Message: "Change", Files: []string{}, Author: directory.ByDeveloper,
		AcceptedAt: time.Now().UTC().Truncate(time.Millisecond), Definition: d, Digests: map[string]string{}, Answer: &linkv1.PushCommitResponse{Live: true}}
	if _, err := directory.Live(ctx, tx, agentID); errors.Is(err, directory.ErrNotFound) {
		if err := directory.Create(ctx, tx, agentID, "", true); err != nil {
			return nil, err
		}
	}
	state, err := directory.ReadState(ctx, tx, agentID)
	if err != nil {
		return nil, err
	}
	v.Previous = state.LiveCommit
	return v, directory.Accept(ctx, tx, agentID, directory.Next{Version: v, Good: state.GoodCommit, Left: directory.StatusReplaced})
}
