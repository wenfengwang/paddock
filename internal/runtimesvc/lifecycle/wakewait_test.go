// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func wakeFailedInfo(err error) (*status.Status, *errdetails.ErrorInfo) {
	st := status.Convert(err)
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == sandboxerr.ReasonWakeFailed {
			return st, info
		}
	}
	return st, nil
}

func (e *env) list() error {
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	_, err := e.rt.ListEntries(ctx, &svcv1.ListEntriesRequest{AgentId: e.agent, Path: "/home/user"})
	return err
}

func TestAFailedWakeAnswersItsWaitersAtOnce(t *testing.T) {
	for _, c := range []struct {
		name      string
		cause     error
		message   string
		permanent bool
	}{
		{"transient", errors.New("resume: dial tcp 10.1.2.3:443: connection refused"), "the sandbox did not wake", false},
		{"permanent", &sandbox.Refused{Reason: "paddockd 0.9.9 is not published", Err: errors.New("resume: dial tcp 10.1.2.3:443")},
			"paddockd 0.9.9 is not published", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachKit(t, func(t *testing.T, k *kit) {
				e := newEnv(t, k)
				e.wake(ids.New("evt"))
				e.sleep()
				k.provider.FailResume(c.cause)
				start := time.Now()
				errs := make(chan error, 3)
				for range 3 {
					go func() { errs <- e.list() }()
				}
				var got []error
				for range 3 {
					got = append(got, <-errs)
				}
				if d := time.Since(start); d > wait/2 {
					t.Fatalf("the waiters of a failed wake took %v", d)
				}
				r := e.record()
				if r.State != lifecycle.Sleeping || r.Failures != 1 || r.LastWakeError != c.message || (r.WakeError != "") != c.permanent {
					t.Fatalf("after the failed wake: %+v", r)
				}
				want := corejson.FormatTime(r.RetryAt)
				for _, err := range got {
					st, info := wakeFailedInfo(err)
					if info == nil || st.Code() != codes.Unavailable || st.Message() != c.message || info.GetMetadata()[sandboxerr.RetryAtKey] != want {
						t.Fatalf("a waiter of the failed wake got %v (%v)", err, info)
					}
				}

				start = time.Now()
				err := e.list()
				if d := time.Since(start); d > wait/2 {
					t.Fatalf("a request within the backoff took %v", d)
				}
				if _, info := wakeFailedInfo(err); info == nil {
					t.Fatalf("a request within the backoff got %v", err)
				}
				if r := e.record(); r.Failures != 1 {
					t.Fatalf("a request within the backoff woke again: %+v", r)
				}

				k.provider.FailResume(nil)
				release := k.provider.HoldResume()
				e.clock.Advance(r.RetryAt.Sub(e.clock.Now()) + time.Second)
				done := make(chan error, 1)
				go func() { done <- e.list() }()
				for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
					if r := e.record(); r.State == lifecycle.Waking && r.OpID != "" {
						break
					}
					if time.Now().After(deadline) {
						release()
						t.Fatalf("no wake ran after the backoff: %+v", e.record())
					}
				}
				select {
				case err := <-done:
					release()
					t.Fatalf("a waiter on a running wake returned %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				release()
				if err := <-done; err != nil {
					t.Fatalf("a waiter on the wake that succeeded: %v", err)
				}
				if r := e.record(); r.State != lifecycle.Awake || r.Failures != 0 || r.LastWakeError != "" || r.WakeError != "" {
					t.Fatalf("after the wake: %+v", r)
				}
			})
		})
	}
}

func TestRequestsThatWaitForAWakeHoldNoConnection(t *testing.T) {
	k := e2bKit(t)
	e := newEnvWith(t, k, apiFake{}, func(o *lifecycle.Options) {
		cfg := o.Pool.Config()
		cfg.MaxConns = 2
		small, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(small.Close)
		o.Pool = small
	})
	awake := e.agent
	e.wake("")
	release := sync.OnceFunc(k.provider.HoldResume())
	defer release()
	e.agent = ids.New("agt")
	answers := make(chan error, 8)
	for range cap(answers) {
		go func() { answers <- e.list() }()
	}
	e.until("no wake began", func() bool { r := e.record(); return r != nil && r.OpID != "" })
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	for range 20 {
		if _, err := e.rt.ListEntries(ctx, &svcv1.ListEntriesRequest{AgentId: awake, Path: "/home/user"}); err != nil {
			t.Fatalf("a request for another agent: %v", err)
		}
	}
	release()
	for range cap(answers) {
		if err := <-answers; err != nil {
			t.Errorf("a request that waited: %v", err)
		}
	}
}

func TestAProviderThatNeverAnswers(t *testing.T) {
	k := e2bKit(t)
	e := newEnvWith(t, k, apiFake{}, func(o *lifecycle.Options) { o.Timings.Step = time.Second })
	other := e.agent
	e.wake("")
	release := sync.OnceFunc(k.provider.HoldResume())
	defer release()
	hanging := ids.New("agt")
	if err := e.svc.Wake(e.ctx, hanging, "message", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Sleep(e.ctx, other); err != nil {
		t.Fatal(err)
	}
	e.until("the sleep of another agent waits for it", func() bool { return e.record().State == lifecycle.Sleeping })
	e.agent = hanging
	r := e.settle("the wake that hangs", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if e.assertPaused(r.SandboxID); !strings.Contains(e.logs.String(), "it took longer than 1s") {
		t.Fatalf("after a wake without an answer: %+v, the log: %s", r, e.logs)
	}
	release()
	e.clock.Advance(time.Minute)
	e.svc.Tick(e.ctx)
	e.settle("the wake after it", inState(lifecycle.Awake))
}
