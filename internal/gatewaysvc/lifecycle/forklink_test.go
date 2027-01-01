// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func heldError(err error) bool {
	return status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "a fork holds the agent")
}

func TestBeginForkFencesTheSource(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("i1", linkv1.Start_START_FIRST_BOOT)
	target := ids.New("agt")
	if err := e.svc.BeginFork(e.ctx, e.agent, target, "op_1", ""); err != nil {
		t.Fatal(err)
	}
	if err := d.ended(); err == nil {
		t.Fatal("the source's link stayed open")
	}
	if err := e.hello("i1b"); !heldError(err) {
		t.Fatalf("a Hello during the fork: %v", err)
	}
	if err := e.svc.EndFork(e.ctx, e.agent, "op_1"); err != nil {
		t.Fatal(err)
	}

	d, _ = e.connect("i2", linkv1.Start_START_REBOOT)
	if err := pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error {
		_, err := projection.HoldFork(e.ctx, tx, e.agent, "op_2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	head := e.head().Offset
	d.append(e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
	if err := d.ended(); !heldError(err) {
		t.Fatalf("a daemon append through a link opened before the hold: %v", err)
	}
	if h := e.head().Offset; h != head {
		t.Fatalf("the held append moved the head from %d to %d", head, h)
	}
	if err := e.svc.EndFork(e.ctx, e.agent, "op_2"); err != nil {
		t.Fatal(err)
	}
	if err := e.hello("i3"); err != nil {
		t.Fatalf("a Hello after the fork: %v", err)
	}
}
