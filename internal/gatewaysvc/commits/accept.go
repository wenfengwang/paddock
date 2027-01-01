// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type incoming struct {
	agentID string
	author  string
	actor   *corev1.Actor
	eventID string
	session string
	loaded  *linkv1.LoadedEntries
	make    maker
	load    loader
	also    composer
	// asked says that the api has checked the definition, sameEntries that the
	// commit leaves the inbox alone, and failed that the live version did not
	// start.
	asked       bool
	sameEntries bool
	failed      bool
}

// composer makes the events that go with a commit. There is none when the commit would change nothing.
type composer func(ctx context.Context, tx pgx.Tx, accepted *corev1.Event) ([]*corev1.Event, error)

type candidate struct {
	directory.Next
	entries *inbox.Change
	lines   []string
	plan    *inbox.Plan
}

var errSame = errors.New("commits: the commit changes nothing")

func (s *Service) accept(ctx context.Context, in incoming) (*directory.Version, error) {
	var live *directory.Version
	err := s.opts.Control.Prepared(ctx, in.agentID, func() (func(tx *eventstore.Tx) error, error) {
		if err := control.Writable(ctx, s.opts.Pool, in.agentID); err != nil {
			return nil, err
		}
		base, err := directory.Live(ctx, s.opts.Pool, in.agentID)
		if err != nil {
			return nil, err
		}
		var c *candidate
		err = s.opts.Directory.Do(ctx, in.agentID, func(r *directory.Repo) error {
			if r.State.LiveCommit != base.CommitID {
				return directory.ErrStale
			}
			var err error
			c, err = s.examine(ctx, r, in, base)
			return err
		})
		if live = base; c != nil {
			live = c.Version
		}
		if err != nil && !errors.Is(err, errSame) {
			return nil, asRefused(err)
		}
		return func(tx *eventstore.Tx) error {
			if err := control.Writable(ctx, tx, in.agentID); err != nil {
				return err
			}
			return s.write(ctx, tx, in, c)
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return live, nil
}

func (s *Service) write(ctx context.Context, tx *eventstore.Tx, in incoming, c *candidate) error {
	var events []*corev1.Event
	var accepted *corev1.Event
	if c != nil {
		accepted = c.accepted(in)
		if known, err := tx.Repeated(ctx, accepted); err != nil || known {
			return cmp.Or(err, directory.ErrStale)
		}
		planned, err := s.plan(ctx, tx, in, c)
		if err != nil {
			return err
		}
		events = append([]*corev1.Event{accepted}, planned...)
	}
	if in.also != nil {
		more, err := in.also(ctx, tx, accepted)
		if err != nil {
			return err
		}
		events = append(events, more...)
	}
	if err := tx.Append(ctx, events...); err != nil || c == nil {
		return err
	}
	if err := directory.Accept(ctx, tx, in.agentID, c.Next); err != nil || c.plan == nil {
		return err
	}
	return c.plan.Apply(tx)
}

func (c *candidate) accepted(in incoming) *corev1.Event {
	v := c.Version
	data := &corev1.AgentCommitAcceptedData{Commit: v.CommitID, Message: v.Message, Files: v.Files, Author: &corev1.CommitAuthor{Kind: v.Author}}
	if data.Files == nil {
		data.Files = []string{}
	}
	if v.Previous != "" {
		data.Previous = &v.Previous
	}
	if v.SessionID != "" {
		data.Author.SessionId = &v.SessionID
	}
	return &corev1.Event{Id: in.eventID, Actor: in.actor, Data: &corev1.EventData{Data: &corev1.EventData_AgentCommitAccepted{AgentCommitAccepted: data}}}
}

// plan settles what the commit does to the entries. Between examine and here
// their events may have come, run or failed, so what examine planned is only
// good for a refusal.
func (s *Service) plan(ctx context.Context, tx pgx.Tx, in incoming, c *candidate) ([]*corev1.Event, error) {
	c.Answer = &linkv1.PushCommitResponse{Live: true, Lines: c.lines}
	if c.entries == nil {
		return nil, nil
	}
	plan, err := s.opts.Inbox.Plan(ctx, tx, *c.entries)
	if err != nil {
		return nil, err
	}
	if len(plan.Problems) > 0 {
		return nil, directory.ErrStale
	}
	c.plan = plan
	c.Answer.Reruns, c.Answer.Lines = plan.Reruns, slices.Concat(plan.Lines, c.lines)
	return plan.Events, nil
}

func (s *Service) examine(ctx context.Context, r *directory.Repo, in incoming, base *directory.Version) (*candidate, error) {
	commit, err := in.make(ctx, r)
	if err != nil {
		return nil, err
	}
	t, err := r.Tree(ctx, commit.ID)
	if err != nil {
		return nil, err
	}
	d, problems, err := agentdir.Read(t)
	if err != nil {
		return nil, err
	}
	add := func(more []string, err error) error {
		problems = append(problems, more...)
		return err
	}
	if err := add(agentdir.Check(t, d)); err != nil {
		return nil, err
	}
	was, err := r.Tree(ctx, base.CommitID)
	if err != nil {
		return nil, err
	}
	changes := t.Changes(was)
	files := make([]string, len(changes))
	for i, c := range changes {
		files[i] = c.Path
	}
	var asked *svcv1.CheckDefinitionResponse
	if !in.asked {
		if asked, err = s.ask(ctx, in.agentID, base.Definition, d.Definition); err != nil {
			return nil, err
		}
		problems = append(problems, asked.GetProblems()...)
	}
	loaded := in.loaded
	if in.load != nil && len(problems) == 0 {
		if loaded, err = in.load(ctx, r, commit.ID, d.Inbox, files); err != nil {
			return nil, err
		}
	}
	if in.author != directory.ByPaddock {
		if err := add(checkListed(t, d, changes, loaded)); err != nil {
			return nil, err
		}
	}
	c := &candidate{}
	if !in.sameEntries {
		c.entries = &inbox.Change{AgentID: in.agentID, Commit: commit.ID, Author: in.author, Entries: d.Inbox, Files: files, Loaded: loaded,
			Actor: in.actor, Cause: &in.eventID}
		plan, err := s.opts.Inbox.Plan(ctx, s.opts.Pool, *c.entries)
		if err != nil {
			return nil, err
		}
		problems = append(problems, plan.Problems...)
	}
	if len(problems) > 0 {
		return nil, &Refused{Reasons: problems}
	}
	v := &directory.Version{
		CommitID: commit.ID, Previous: base.CommitID, Message: commit.Message, Author: in.author, SessionID: in.session, Files: files,
		AcceptedAt: s.now(), Definition: d.Definition,
	}
	if v.TemplateVersion, err = r.TemplateVersion(ctx, commit.ID, base); err != nil {
		return nil, err
	}
	if v.Digests, err = agentdir.Digests(t, d.Definition); err != nil {
		return nil, err
	}
	c.Next = directory.Next{Version: v, Good: r.State.GoodCommit, Left: directory.StatusReplaced}
	if in.failed {
		c.Left = directory.StatusRolledBack
	}
	if c.Good != "" {
		good, err := directory.Find(ctx, s.opts.Pool, in.agentID, c.Good)
		if err != nil {
			return nil, err
		}
		v.Proved = startsAlike(good, v)
	}
	own, err := s.ownSettings(ctx, in.session)
	if err != nil {
		return nil, err
	}
	c.lines = (&difference{was: base, is: v, unset: asked.GetUnsetSecrets(), own: own}).lines()
	if c.Skills, err = newSkills(t, in.agentID, base, v); err != nil {
		return nil, err
	}
	pack, err := r.Pack(ctx, commit.ID, base.CommitID)
	if err != nil {
		return nil, err
	}
	merged, err := r.Merge(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "commits: the packs stay apart", "agent_id", in.agentID, "error", err.Error())
	}
	c.Packs = []*directory.Pack{merged, pack}
	return c, nil
}

// startsAlike says whether a harness that starts on one version starts on the other as well.
func startsAlike(a, b *directory.Version) bool {
	was, is := a.Definition, b.Definition
	same := proto.Equal(was.Config, is.Config) && was.Instructions == is.Instructions && maps.Equal(was.SkillPaths, is.SkillPaths)
	for _, p := range append(slices.Collect(maps.Values(is.SkillPaths)), is.Instructions) {
		same = same && a.Digests[p] == b.Digests[p]
	}
	return same
}

// newSkills has the files of the skills that the version before v did not have so.
func newSkills(t *directory.Tree, agentID string, base, v *directory.Version) ([]*directory.Skill, error) {
	var out []*directory.Skill
	had := slices.Collect(maps.Values(base.Digests))
	for _, dir := range v.Definition.SkillPaths {
		if slices.Contains(had, v.Digests[dir]) {
			continue
		}
		files, err := agentdir.SkillFiles(t, dir)
		if err != nil {
			return nil, err
		}
		out = append(out, &directory.Skill{AgentID: agentID, Digest: v.Digests[dir], Files: files})
	}
	return out, nil
}

func (s *Service) ownSettings(ctx context.Context, sessionID string) (*corev1.LayerConfig, error) {
	if sessionID == "" {
		return &corev1.LayerConfig{}, nil
	}
	sess, err := projection.ReadSession(ctx, s.opts.Pool, sessionID)
	if err == nil && sess == nil {
		err = projection.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("commits: read the own settings of %s: %w", sessionID, err)
	}
	return sess.Own, nil
}
