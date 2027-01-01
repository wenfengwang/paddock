// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"path/filepath"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

// change is what happened to a path. The empty one says that some changes got lost.
type change struct{ path, kind, to string }

func (s *Service) Watch(r *svcv1.WatchRequest, stream grpc.ServerStreamingServer[svcv1.WatchFrame]) error {
	if !filepath.IsAbs(r.GetPath()) {
		return status.Error(codes.InvalidArgument, "watch: the path is absolute")
	}
	select {
	case s.watches <- struct{}{}:
		defer func() { <-s.watches }()
	default:
		return status.Errorf(codes.ResourceExhausted, "watch: %d watches run already", maxWatches)
	}
	w, err := newWatcher(sandboxlayout.HostPath(s.cfg.Root, r.GetPath()))
	if err != nil {
		return err
	}
	defer w.close()
	ctx := stream.Context()
	defer context.AfterFunc(ctx, w.close)()
	for news := []change{{}}; ; {
		for _, c := range news {
			f := &svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Resync{Resync: &svcv1.WatchResync{}}}
			if c != (change{}) {
				wc := &svcv1.WatchChange{Path: s.inside(c.path), Kind: c.kind}
				if c.to != "" {
					to := s.inside(c.to)
					wc.To = &to
				}
				f.Frame = &svcv1.WatchFrame_Change{Change: wc}
			}
			if err := stream.Send(f); err != nil {
				return err
			}
		}
		if news, err = w.next(); ctx.Err() != nil {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func (s *Service) inside(host string) string {
	rel, err := filepath.Rel(s.cfg.Root, host)
	if err != nil {
		return host
	}
	return filepath.Join("/", rel)
}
