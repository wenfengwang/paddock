// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"fmt"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (d *Daemon) request(r *linkv1.Request) {
	switch q := r.GetQuery(); {
	case d.expired(r):
	case q == linkv1.Query_QUERY_WORK:
		d.reply(r, &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: d.work()}})
	case q == linkv1.Query_QUERY_CHECK_COMMIT:
		d.checkCommit(r)
	default:
		d.replyError(r, fmt.Sprintf("unknown query %v", q))
	}
}

func (d *Daemon) expired(r *linkv1.Request) bool {
	return r.GetDeadline() != nil && !d.now().Before(r.GetDeadline().AsTime())
}

func (d *Daemon) queryContext(r *linkv1.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(d.ctx)
	if r.GetDeadline() != nil {
		t := d.cfg.Clock.AfterFunc(r.GetDeadline().AsTime().Sub(d.now()), cancel)
		return ctx, func() { t.Stop(); cancel() }
	}
	return ctx, cancel
}

func (d *Daemon) work() *linkv1.Work {
	holds := d.holds()
	return &linkv1.Work{Hold: len(holds) > 0, Holds: &corev1.StringList{Values: holds}}
}

func (d *Daemon) checkCommit(r *linkv1.Request) {
	c := r.GetCheckCommit()
	d.bg.Go(func() {
		ctx, cancel := d.queryContext(r)
		defer cancel()
		loaded, err := d.dir.Check(ctx, c.GetCommit(), c.GetPack())
		d.post(func() {
			if err != nil {
				d.replyError(r, err.Error())
				return
			}
			d.reply(r, &linkv1.QueryResult{Result: &linkv1.QueryResult_LoadedEntries{LoadedEntries: loaded}})
		})
	})
}

func (d *Daemon) reply(r *linkv1.Request, res *linkv1.QueryResult) {
	if d.expired(r) {
		return
	}
	d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: r.GetRequestId(),
		Outcome: &linkv1.Reply_Result{Result: res}}}})
}

func (d *Daemon) replyError(r *linkv1.Request, msg string) {
	if d.expired(r) {
		return
	}
	d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: r.GetRequestId(),
		Outcome: &linkv1.Reply_Error{Error: &linkv1.CallError{Code: "failed", Message: msg}}}}})
}
