// SPDX-License-Identifier: AGPL-3.0-only

package signedtoken

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func Bearer(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func VerifyIncoming(ctx context.Context, v Verifier, audience string, now time.Time) (Claims, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return Claims{}, status.Error(codes.Unauthenticated, "missing credential")
	}
	c, err := v.Verify(Bearer(vals[0]), audience, now)
	if errors.Is(err, ErrExpired) {
		return Claims{}, status.Error(codes.Unauthenticated, "expired credential")
	}
	if err != nil {
		return Claims{}, status.Error(codes.Unauthenticated, "invalid credential")
	}
	return c, nil
}

func WithBearer(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}
