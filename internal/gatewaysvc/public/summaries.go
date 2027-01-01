// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func (s *Server) summaries(ctx context.Context, q projection.Querier,
	recs []*projection.Session) (map[string]*publicv1.SessionSummary, error) {
	sessions := make([]viewstore.Session, len(recs))
	for i, rec := range recs {
		sessions[i] = viewOf(rec)
	}
	out, err := s.views.Summaries(ctx, q, sessions)
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		if out[rec.ID] == nil {
			out[rec.ID] = view.Untold(corejson.FormatTime(rec.LastActivityAt))
		}
	}
	return out, nil
}
