// SPDX-License-Identifier: AGPL-3.0-only

// Package commits is the one way into an agent's directory: whoever makes a
// commit, it is checked here, and one append makes it the live version.
package commits

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type Options struct {
	Pool      *pgxpool.Pool
	Directory *directory.Cache
	Control   *control.Service
	Inbox     *inbox.Service
	Api       Api
	Link      Link
	Lifecycle Lifecycle
	Now       func() time.Time
	Log       *slog.Logger
}

type Api interface {
	GetTemplateBundle(ctx context.Context, r *svcv1.GetTemplateBundleRequest,
		opts ...grpc.CallOption) (grpc.ServerStreamingClient[svcv1.TemplateBundleChunk], error)
	CheckDefinition(ctx context.Context, r *svcv1.CheckDefinitionRequest,
		opts ...grpc.CallOption) (*svcv1.CheckDefinitionResponse, error)
	GetLatestTemplate(ctx context.Context, r *svcv1.GetLatestTemplateRequest,
		opts ...grpc.CallOption) (*svcv1.TemplateRelease, error)
}

type Link interface {
	CheckCommit(ctx context.Context, agentID string, c *linkv1.CheckCommit, deadline time.Time) (*linkv1.Reply, error)
}

type Lifecycle interface {
	Wake(ctx context.Context, agentID, trigger, cause string)
}

type Service struct {
	opts Options
	log  *slog.Logger

	loadLimit        time.Duration
	templateInterval time.Duration
}

func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Service{opts: opts, log: opts.Log, loadLimit: loadLimit, templateInterval: templateInterval}
}

func (s *Service) now() time.Time { return s.opts.Now().UTC().Truncate(time.Millisecond) }

const (
	nothingChanged = "Nothing changed. What was running keeps running."
	selfEditOff    = "the developer has turned off self-changes for this agent."
	behind         = "your copy is behind: %s %q went live after it. Run git pull, then commit again."
	behindTheirs   = "your copy is behind: %s %q went live after it, by the developer. Run git pull, then commit again; what you change of theirs is replaced for everybody."
	leftBehind     = "%[1]s is live, and your history no longer has it. Run git reset --soft %[1]s, then commit again."
)

// Refused is a commit that is not live, with a reason for each problem.
type Refused struct{ Reasons []string }

func refused(format string, args ...any) error {
	return &Refused{Reasons: []string{fmt.Sprintf(format, args...)}}
}

func (e *Refused) Error() string { return "commits: refused: " + strings.Join(e.Reasons, "\n") }

// Text is what git commit prints in the sandbox.
func (e *Refused) Text() string {
	var b strings.Builder
	for _, r := range e.Reasons {
		b.WriteString("Rejected: " + r + "\n")
	}
	return b.String() + nothingChanged
}

// Unwrap is the refusal as the API has it, and GRPCStatus as the api service gets it, which knows what it asked for.
func (e *Refused) Unwrap() error              { return apierror.Invalid("body", "%s", e.Text()) }
func (e *Refused) GRPCStatus() *status.Status { return status.New(codes.InvalidArgument, e.Text()) }

func short(commit string) string { return commit[:min(7, len(commit))] }

const maxTitle = 70

func title(message string) string {
	t, _, _ := strings.Cut(message, "\n")
	if r := []rune(t); len(r) > maxTitle {
		t = strings.TrimSpace(string(r[:maxTitle])) + "…"
	}
	return t
}

func asRefused(err error) error {
	var r *directory.Refusal
	if errors.As(err, &r) {
		return &Refused{Reasons: r.Problems}
	}
	return err
}
