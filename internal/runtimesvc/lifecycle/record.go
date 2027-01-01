// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const MigrationService = "runtime.lifecycle"

//go:embed migrations
var migrationsFS embed.FS

func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

// The states that a client sees.
const (
	Sleeping = "sleeping"
	Awake    = "awake"
	Lost     = "lost"
)

const (
	HeldRefused    = "refused"
	HeldDaemonHung = "daemon_hung"
)

// Record is all that paddock keeps of one agent's sandbox: what is wanted of it, what is known of it, what the gateway
// still has to be told, and who works on it. It is stored whole, as one document.
type Record struct {
	AgentID string `json:"-"`

	// Wanted.
	Wake     *wake  `json:"wake,omitempty"`     // why a sleeping sandbox is to run, until it does
	Stopping bool   `json:"stopping,omitempty"` // it is to be paused
	Hung     bool   `json:"hung,omitempty"`     // its daemon hangs, and nobody has looked at the sandbox yet
	FromDisk bool   `json:"fromDisk,omitempty"` // its processes are to be started anew
	Recreate *event `json:"recreate,omitempty"` // a lost one is to be replaced, which this event will tell
	Fork     *fork  `json:"fork,omitempty"`     // it is made as a copy of another agent, until that is complete
	Deleted  bool   `json:"deleted,omitempty"`

	// Known.
	SandboxID string    `json:"sandboxId,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Kind      string    `json:"kind,omitempty"`
	Awake     bool      `json:"awake,omitempty"` // the agent is awake, also while the provider has paused its sandbox
	Runs      bool      `json:"runs,omitempty"`  // the provider may be running the sandbox
	Ready     bool      `json:"ready,omitempty"` // its supervisor runs, with the files and the secrets of this run
	Stale     bool      `json:"stale,omitempty"` // its files and its secrets may still be those of the run before
	Lost      bool      `json:"lost,omitempty"`
	Missing   *missing  `json:"missing,omitempty"`   // the provider does not find it
	LentTo    string    `json:"lentTo,omitempty"`    // the copy that is made of it, which alone works on it meanwhile
	Claim     string    `json:"claim,omitempty"`     // the request that made it as a copy
	Recreated string    `json:"recreated,omitempty"` // the request that last replaced a lost one
	UsedUntil time.Time `json:"usedUntil,omitzero"`  // until then somebody may be opening a file or a command in it

	// Tell is what the gateway still has to be told, in order. State is what it has been told, and what a client sees.
	Tell   []owed    `json:"tell,omitempty"`
	TellAt time.Time `json:"tellAt,omitzero"`
	State  string    `json:"state,omitempty"`

	// The next step is not before At. When the last one failed until something changes, Blocked is set, and there is
	// none until somebody asks for the sandbox again. Problem is what a caller is told.
	At       time.Time `json:"at,omitzero"`
	Failures int       `json:"failures,omitempty"`
	Blocked  bool      `json:"blocked,omitempty"`
	Again    bool      `json:"again,omitempty"` // somebody asked while the step ran, so its failure does not count
	Problem  string    `json:"problem,omitempty"`
	Held     string    `json:"held,omitempty"`

	WakeNumber    int64               `json:"wakeNumber,omitempty"`
	Pauses        map[int64]time.Time `json:"pauses,omitempty"` // when the snapshot with each wake number was made
	Reboots       []time.Time         `json:"reboots,omitempty"`
	Resumes       int64               `json:"resumes,omitempty"`
	StartedAt     time.Time           `json:"startedAt,omitzero"`
	RenewAt       time.Time           `json:"renewAt,omitzero"`
	Hosts         HostSet             `json:"hosts,omitzero"`
	RestartDaemon bool                `json:"restartDaemon,omitempty"` // its daemon has the environment of other hosts
	IdleSleep     *time.Duration      `json:"idleSleep,omitempty"`     // as the gateway was told
	Run           run                 `json:"run,omitzero"`

	Op *op `json:"op,omitempty"`
}

type wake struct {
	Trigger string `json:"trigger"`
	Cause   string `json:"cause,omitempty"`
}

// fork is what a copy is made from. The gateway holds both agents for Op once Begun. Problem says why the copy failed; it
// is set before the copy begins, for a process that ends.
type fork struct {
	Source  string `json:"source"`
	Op      string `json:"op"`
	Stop    string `json:"stop"` // the event that tells the stop of the source
	Begun   bool   `json:"begun,omitempty"`
	Problem string `json:"problem,omitempty"`
}

type missing struct {
	Since  time.Time `json:"since"`
	Checks int       `json:"checks,omitempty"`
}

// owed is one of: an event, the end of a fork, or that what a sleep held back is delivered again. State is the agent's from
// then on, if it changes.
type owed struct {
	Event   event  `json:"event,omitzero"`
	EndFork string `json:"endFork,omitempty"`
	Deliver bool   `json:"deliver,omitempty"`
	State   string `json:"state,omitempty"`
}

type event struct{ *svcv1.SandboxEvent }

func (e event) MarshalJSON() ([]byte, error) { return protojson.Marshal(e.SandboxEvent) }

func (e *event) UnmarshalJSON(b []byte) error {
	e.SandboxEvent = &svcv1.SandboxEvent{}
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, e.SandboxEvent)
}

// op is the lease of the operation that works on the record. After Until the record belongs to whoever takes it next, who
// does the step again from its beginning.
type op struct {
	ID    string    `json:"id"`
	Until time.Time `json:"until"`
}

// run is what is counted for usage: since when the sandbox runs, and how large it is or was when it last ran.
type run struct {
	Since     time.Time `json:"since,omitzero"`
	VCPUs     *float64  `json:"vcpus,omitempty"`
	MemoryGiB *float64  `json:"memoryGib,omitempty"`
}

type HostSet struct {
	GatewayAddr   string `json:"gatewayAddr"`
	ModelEndpoint string `json:"modelEndpoint"`
}

type step string

const (
	none    step = ""
	tell    step = "tell the gateway"
	destroy step = "delete"
	replace step = "recreate"
	copying step = "fork"
	unfork  step = "end the fork"
	look    step = "look for"
	stop    step = "pause"
	examine step = "examine"
	keep    step = "keep"
	start   step = "wake"
)

// next is the step that the record needs, and when. Nothing else decides that. A daemon that is started anew must find in
// the log what was before it; nothing else waits until the gateway answers.
func (r *Record) next() (step, time.Time) {
	st := r.wanted()
	anew := st == start && (!r.Awake || r.FromDisk)
	if len(r.Tell) > 0 && r.LentTo == "" && (st == none || anew || !r.TellAt.After(r.At)) {
		return tell, r.TellAt
	}
	return st, r.At
}

func (r *Record) wanted() step {
	switch {
	case r.Deleted && !r.Blocked:
		return destroy
	case r.Recreate != nil && !r.Deleted:
		return replace
	case r.Deleted, r.Lost, r.LentTo != "":
		return none
	case r.Fork != nil && r.Fork.Begun && r.Fork.Problem == "":
		return copying
	case r.Fork != nil:
		return unfork
	case r.Missing != nil:
		return look
	case r.Stopping, r.halfStarted():
		return stop
	case r.Blocked:
		return none
	case r.Hung:
		return examine
	case r.Awake && r.Ready:
		return keep
	case r.Awake, r.Wake != nil:
		return start
	}
	return none
}

// halfStarted says that a wake failed after it may have started the sandbox, which is paused before the next one.
func (r *Record) halfStarted() bool { return r.Runs && !r.Awake && r.Failures > 0 }

func (r *Record) ready() bool {
	return r.State == Awake && r.Ready && !r.Stopping && !r.Deleted && r.Missing == nil && r.LentTo == ""
}

// counted says whether the sandbox's time is usage: while the agent is awake, and while a fork uses its sandbox.
func (r *Record) counted() bool {
	forks := r.LentTo != "" || r.Fork != nil || r.Wake != nil && r.Wake.Trigger == TriggerFork
	return !r.Deleted && !r.Lost && (r.Awake || r.Runs && forks)
}

func (r *Record) exists() error {
	switch {
	case r == nil, r.Deleted:
		return ErrNotFound
	case r.Lost:
		return ErrLost
	}
	return nil
}

// empty says that nothing is recorded: a time for the next step alone is nothing. Such a record is not kept.
func (r *Record) empty() bool {
	rest := *r
	rest.At = time.Time{}
	doc, _ := json.Marshal(rest)
	return string(doc) == "{}"
}

type store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

var errUnreadable = errors.New("cannot be read")

func (s store) list(ctx context.Context, which string, args ...any) ([]*Record, error) {
	rows, err := s.pool.Query(ctx, `SELECT agent_id, record FROM runtime_sandboxes `+which, args...)
	if err != nil {
		return nil, fmt.Errorf("lifecycle: read records: %w", err)
	}
	var out []*Record
	var unread error
	var id string
	var doc []byte
	_, err = pgx.ForEachRow(rows, []any{&id, &doc}, func() error {
		r := &Record{AgentID: id}
		if err := json.Unmarshal(doc, r); err != nil {
			unread = errors.Join(unread, fmt.Errorf("lifecycle: the record of %s %w: %w", id, errUnreadable, err))
			return nil
		}
		out = append(out, r)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("lifecycle: read records: %w", err)
	}
	return out, unread
}

func (s *Service) readable(ctx context.Context, which string, args ...any) ([]*Record, error) {
	recs, err := s.store.list(ctx, which, args...)
	if errors.Is(err, errUnreadable) {
		s.log.Error("lifecycle: some records are left out", "alert", true, "error", err)
		err = nil
	}
	return recs, err
}

func scan(row pgx.CollectableRow) (*Record, error) {
	r := &Record{}
	var id string
	err := row.Scan(&id, r)
	r.AgentID = id
	return r, err
}

func (s store) get(ctx context.Context, agentID string) (*Record, error) {
	found, err := s.list(ctx, `WHERE agent_id = $1`, agentID)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return found[0], nil
}

var errUnchanged = errors.New("lifecycle: nothing changed")

// update changes the record of an agent, and makes one for an agent that has none. With other it changes that agent's in
// the same transaction, and locks both in the order of their ids. A change that returns errUnchanged writes nothing.
func (s store) update(ctx context.Context, agentID, other string,
	change func(r, other *Record) error) (*Record, error) {
	recs, before := map[string]*Record{agentID: nil, cmp.Or(other, agentID): nil}, map[string]Record{}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, id := range slices.Sorted(maps.Keys(recs)) {
			rows, _ := tx.Query(ctx, `INSERT INTO runtime_sandboxes (agent_id) VALUES ($1)
ON CONFLICT (agent_id) DO UPDATE SET agent_id = excluded.agent_id RETURNING agent_id, record`, id)
			r, err := pgx.CollectExactlyOneRow(rows, scan)
			if err != nil {
				return fmt.Errorf("lifecycle: lock the record of %s: %w", id, err)
			}
			recs[id], before[id] = r, *r
		}
		if err := change(recs[agentID], recs[other]); err != nil {
			return err
		}
		for id, r := range recs {
			if err := s.write(ctx, tx, before[id], r); err != nil {
				return fmt.Errorf("lifecycle: write the record of %s: %w", id, err)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errUnchanged) {
		return nil, err
	}
	return recs[agentID], nil
}

func (s store) write(ctx context.Context, tx pgx.Tx, before Record, r *Record) error {
	if err := s.count(ctx, tx, before, r); err != nil {
		return err
	}
	if r.empty() {
		_, err := tx.Exec(ctx, `DELETE FROM runtime_sandboxes WHERE agent_id = $1`, r.AgentID)
		return err
	}
	st, at := r.next()
	due := &at
	if r.Op != nil {
		due = &r.Op.Until
	} else if st == none {
		due = nil
	}
	_, err := tx.Exec(ctx, `UPDATE runtime_sandboxes SET record = $2, due_at = $3 WHERE agent_id = $1`, r.AgentID, r, due)
	return err
}
