// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/rows"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	ByAgent     = "agent"
	ByDeveloper = "developer"
	ByPaddock   = "paddock"

	StatusLive       = "live"
	StatusReplaced   = "replaced"
	StatusRolledBack = "rolled_back"

	partSize = 1 << 20
	// keptSkills is how many versions behind the live one still have the files of their skills, for who reads one meanwhile.
	keptSkills = 8
)

var (
	ErrNotFound  = errors.New("directory: not found")
	ErrAmbiguous = errors.New("directory: more than one commit has a name that starts so")
	ErrStale     = errors.New("directory: the live version or the packs changed meanwhile")
	errPackGone  = errors.New("directory: the pack was merged meanwhile")
)

var (
	agents   = rows.Table[Agent]{Name: "gw_agent_directory", Key: 1}
	versions = rows.Table[Version]{Name: "gw_agent_commits", Key: 2}
	skills   = rows.Table[Skill]{Name: "gw_agent_skills", Key: 2}
	packs    = rows.Table[storedPack]{Name: "gw_agent_packs", Key: 2}
)

type Agent struct {
	AgentID      string
	LiveCommit   string
	GoodCommit   string
	SelfEdit     bool
	TemplateName string
}

type Version struct {
	AgentID         string
	Number          int64
	CommitID        string
	Previous        string
	Message         string
	Author          string
	SessionID       string
	Files           []string
	Status          string
	Proved          bool
	AcceptedAt      time.Time
	TemplateVersion int64
	Definition      *linkv1.Definition
	Digests         map[string]string
	Answer          *linkv1.PushCommitResponse
}

// Skill has the files of a skill's directory, by the digest of it.
type Skill struct {
	AgentID string
	Digest  string
	Files   map[string][]byte
}

// Next is a version that shall go live. Its Previous and Good are the live and the last good version that it was checked
// against, and Left is the status that the live one is left with.
type Next struct {
	*Version
	Good   string
	Left   string
	Skills []*Skill
	Packs  []*Pack
}

// storedPack is a pack without its data. Templates are the commits of the
// template's versions in it.
type storedPack struct {
	AgentID   string
	Number    int64
	Checksum  string
	Templates map[int64]string
	Size      int64
}

type Pack struct {
	Data      []byte
	Templates map[int64]string
	replaces  []*storedPack
}

type State struct {
	Agent
	Templates map[int64]string
	LastPack  int64
	packs     []*storedPack
}

func (p *storedPack) name() string { return "pack-" + p.Checksum }

func ReadState(ctx context.Context, q rows.Querier, agentID string) (*State, error) {
	return readState(ctx, q, "agent_id = $1", agentID)
}

func lock(ctx context.Context, tx pgx.Tx, agentID string) (*State, error) {
	s, err := readState(ctx, tx, "agent_id = $1 FOR UPDATE", agentID)
	if err == nil && s.AgentID == "" {
		return nil, ErrNotFound
	}
	return s, err
}

func readState(ctx context.Context, q rows.Querier, where, agentID string) (*State, error) {
	s := &State{Templates: map[int64]string{}}
	found, err := agents.Read(ctx, q, where, agentID)
	if err != nil {
		return nil, err
	}
	for _, a := range found {
		s.Agent = *a
	}
	// The packs come second, so they have the live version.
	if s.packs, err = packs.Read(ctx, q, "agent_id = $1 ORDER BY number", agentID); err != nil {
		return nil, err
	}
	for _, p := range s.packs {
		s.LastPack = p.Number
		maps.Copy(s.Templates, p.Templates)
	}
	return s, nil
}

func (p *storedPack) read(ctx context.Context, q rows.Querier, each func(part []byte, last bool) error) error {
	for from := int64(0); from < p.Size; from += partSize {
		found, _ := q.Query(ctx, `SELECT substring(data FROM $4 FOR $5) FROM gw_agent_packs WHERE agent_id = $1 AND number = $2 AND checksum = $3`,
			p.AgentID, p.Number, p.Checksum, from+1, partSize)
		part, err := pgx.CollectExactlyOneRow(found, pgx.RowTo[[]byte])
		if errors.Is(err, pgx.ErrNoRows) {
			return errPackGone
		}
		if err != nil {
			return fmt.Errorf("directory: read pack %d of %s: %w", p.Number, p.AgentID, err)
		}
		if err := each(part, from+partSize >= p.Size); err != nil {
			return err
		}
	}
	return nil
}

func SendPacks(ctx context.Context, q rows.Querier, agentID string, after int64, send func(number int64, part []byte, last bool) error) error {
	for {
		next, err := packs.Read(ctx, q, "agent_id = $1 AND number > $2 ORDER BY number LIMIT 1", agentID, after)
		if err != nil || len(next) == 0 {
			return err
		}
		after = next[0].Number
		if err := next[0].read(ctx, q, func(part []byte, last bool) error { return send(after, part, last) }); err != nil {
			return err
		}
	}
}

func write(ctx context.Context, tx pgx.Tx, batch *pgx.Batch) error {
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("directory: %w", err)
	}
	return nil
}

func Create(ctx context.Context, tx pgx.Tx, agentID, template string, selfEdit bool) error {
	batch := &pgx.Batch{}
	agents.Write(batch, &Agent{AgentID: agentID, TemplateName: template, SelfEdit: selfEdit})
	return write(ctx, tx, batch)
}

func SetSelfEdit(ctx context.Context, tx pgx.Tx, agentID string, on bool) error {
	tag, err := tx.Exec(ctx, `UPDATE gw_agent_directory SET self_edit = $2 WHERE agent_id = $1`, agentID, on)
	if err != nil {
		return fmt.Errorf("directory: turn the self-changes of %s on or off: %w", agentID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	return write(ctx, tx, purge(agentID))
}

func purge(agentID string) *pgx.Batch {
	batch := &pgx.Batch{}
	for _, table := range []string{versions.Name, skills.Name, packs.Name} {
		batch.Queue("DELETE FROM "+table+" WHERE agent_id = $1", agentID)
	}
	return batch
}

func Copy(ctx context.Context, tx pgx.Tx, source, target string, sessions map[string]string) error {
	batch := purge(target)
	batch.Queue(`INSERT INTO gw_agent_packs (agent_id, number, checksum, templates, size, data)
SELECT $2, number, checksum, templates, size, data FROM gw_agent_packs WHERE agent_id = $1`, source, target)
	batch.Queue(`INSERT INTO gw_agent_skills SELECT $2, digest, files FROM gw_agent_skills WHERE agent_id = $1`, source, target)
	batch.Queue(`INSERT INTO gw_agent_commits SELECT copied.* FROM gw_agent_commits c, jsonb_populate_record(c, jsonb_build_object(
	'agent_id', $2::text, 'session_id', COALESCE($3::jsonb->>c.session_id, ''))) copied WHERE c.agent_id = $1`, source, target, sessions)
	return write(ctx, tx, batch)
}

// Accept makes a version live if what it was checked against still holds.
func Accept(ctx context.Context, tx pgx.Tx, agentID string, n Next) error {
	s, err := lock(ctx, tx, agentID)
	if err != nil {
		return err
	}
	v := n.Version
	if s.LiveCommit != v.Previous || s.GoodCommit != n.Good || v.Author == ByAgent && !s.SelfEdit {
		return ErrStale
	}
	last, err := versions.Read(ctx, tx, "agent_id = $1 ORDER BY number DESC LIMIT 1", agentID)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	v.AgentID, v.Number, v.Status, s.LiveCommit = agentID, 1, StatusLive, v.CommitID
	for _, was := range last {
		was.Status, v.Number = n.Left, was.Number+1
		versions.Write(batch, was)
	}
	if v.Proved {
		s.GoodCommit = v.CommitID
	}
	versions.Write(batch, v)
	skills.Write(batch, n.Skills...)
	batch.Queue(`DELETE FROM gw_agent_skills WHERE agent_id = $1 AND digest NOT IN (
	SELECT value FROM gw_agent_commits, jsonb_each_text(digests) WHERE agent_id = $1 AND number >= $2)`, agentID, v.Number-keptSkills)
	agents.Write(batch, &s.Agent)
	if err := s.add(batch, n.Packs...); err != nil {
		return err
	}
	return write(ctx, tx, batch)
}

// Prove makes the commits good if live is still the live version. The last
// good version is the newest of all that are good.
func Prove(ctx context.Context, tx pgx.Tx, agentID, live string, commits []string) error {
	s, err := lock(ctx, tx, agentID)
	if err != nil {
		return err
	}
	if s.LiveCommit != live {
		return ErrStale
	}
	batch := &pgx.Batch{}
	batch.Queue(`UPDATE gw_agent_commits SET proved = true WHERE agent_id = $1 AND commit_id = ANY($2) AND status <> $3`, agentID, commits, StatusRolledBack)
	batch.Queue(`UPDATE gw_agent_directory SET good_commit = COALESCE(
	(SELECT commit_id FROM gw_agent_commits WHERE agent_id = $1 AND proved ORDER BY number DESC LIMIT 1), '') WHERE agent_id = $1`, agentID)
	return write(ctx, tx, batch)
}

func AddPack(ctx context.Context, tx pgx.Tx, agentID string, p *Pack) error {
	s, err := lock(ctx, tx, agentID)
	if err != nil {
		return err
	}
	for n := range p.Templates {
		if s.Templates[n] != "" {
			return ErrStale
		}
	}
	batch := &pgx.Batch{}
	if err := s.add(batch, p); err != nil {
		return err
	}
	return write(ctx, tx, batch)
}

// add puts a pack behind the others, or in the place of the last one that it
// replaces.
func (s *State) add(batch *pgx.Batch, added ...*Pack) error {
	for _, p := range added {
		if p == nil {
			continue
		}
		number := s.LastPack + 1
		for _, old := range p.replaces {
			if !slices.ContainsFunc(s.packs, func(is *storedPack) bool { return is.name() == old.name() && is.Number == old.Number }) {
				return ErrStale
			}
			number = old.Number
			batch.Queue(`DELETE FROM gw_agent_packs WHERE agent_id = $1 AND number = $2`, s.AgentID, number)
		}
		s.LastPack = max(s.LastPack, number)
		batch.Queue(`INSERT INTO gw_agent_packs (agent_id, number, checksum, templates, size, data) VALUES ($1, $2, $3, $4, $5, $6)`,
			s.AgentID, number, hex.EncodeToString(p.Data[len(p.Data)-20:]), p.Templates, len(p.Data), p.Data)
	}
	return nil
}

var commitName = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func Find(ctx context.Context, q rows.Querier, agentID, name string) (*Version, error) {
	if !commitName.MatchString(name) {
		return nil, ErrNotFound
	}
	found, err := versions.Read(ctx, q, "agent_id = $1 AND commit_id LIKE $2 || '%' ORDER BY number LIMIT 2", agentID, name)
	if len(found) > 1 {
		return nil, ErrAmbiguous
	}
	return only(found, err)
}

func only(found []*Version, err error) (*Version, error) {
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

const live = `(agent_id, commit_id) IN (SELECT agent_id, live_commit FROM gw_agent_directory WHERE agent_id = ANY($1))`

func Live(ctx context.Context, q rows.Querier, agentID string) (*Version, error) {
	return only(versions.Read(ctx, q, live, []string{agentID}))
}

// Config is the config of a version that is or was live a short time ago, with the files of its skills.
func Config(ctx context.Context, q rows.Querier, v *Version) (*corev1.Config, error) {
	c := &corev1.Config{}
	proto.Merge(c, v.Definition.Config)
	found, err := skills.Read(ctx, q, "agent_id = $1 AND digest = ANY($2)", v.AgentID, slices.Collect(maps.Values(v.Digests)))
	if err != nil {
		return nil, err
	}
	for _, skill := range c.Skills {
		i := slices.IndexFunc(found, func(s *Skill) bool { return s.Digest == v.Digests[v.Definition.SkillPaths[skill.Name]] })
		if i < 0 {
			return nil, fmt.Errorf("%w: the files of the skill %s at %s are gone", ErrStale, skill.Name, v.CommitID)
		}
		skill.Files = found[i].Files
	}
	return c, nil
}

type LiveVersion struct {
	Agent
	Version *Version
}

func Lives(ctx context.Context, q rows.Querier, agentIDs []string) (map[string]*LiveVersion, error) {
	of, err := agents.Read(ctx, q, "agent_id = ANY($1)", agentIDs)
	if err != nil {
		return nil, err
	}
	found, err := versions.Read(ctx, q, live, agentIDs)
	if err != nil {
		return nil, err
	}
	out := map[string]*LiveVersion{}
	for _, a := range of {
		if i := slices.IndexFunc(found, func(v *Version) bool { return v.AgentID == a.AgentID }); i >= 0 {
			out[a.AgentID] = &LiveVersion{Agent: *a, Version: found[i]}
		}
	}
	return out, nil
}

func Since(ctx context.Context, q rows.Querier, agentID string, after int64) ([]*Version, error) {
	return versions.Read(ctx, q, "agent_id = $1 AND number > $2 ORDER BY number", agentID, after)
}

func List(ctx context.Context, q rows.Querier, agentID string, before int64, limit int) ([]*Version, error) {
	return versions.Read(ctx, q, "agent_id = $1 AND ($2 = 0 OR number < $2) ORDER BY number DESC LIMIT $3", agentID, before, limit)
}
