// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/configapi"
	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

type CreateSession struct {
	AgentID      string
	SessionID    string
	EventID      string
	Harness      string
	Config       *corev1.LayerConfig
	Metadata     *structpb.Struct
	ExternalID   *string
	Cwd          *string
	SystemPrompt *string
	Requester    Requester
}

func (s *Service) CreateSession(ctx context.Context, r CreateSession) (int64, error) {
	if r.Harness != "" {
		if err := checkHarness("harness", r.Harness); err != nil {
			return 0, err
		}
	}
	cfg := r.Config
	if cfg == nil {
		cfg = &corev1.LayerConfig{}
	}
	if err := CheckLayer("config.", cfg); err != nil {
		return 0, err
	}
	if r.ExternalID != nil && *r.ExternalID == "" {
		return 0, apierror.Invalid("external_id", "an empty external id")
	}
	meta := r.Metadata
	if meta == nil {
		meta = &structpb.Struct{}
	}
	if err := CheckMetadata("metadata", meta); err != nil {
		return 0, err
	}
	ev := &corev1.Event{Id: r.EventID, SessionId: &r.SessionID, Actor: r.Requester.Actor}
	return s.append(ctx, r.AgentID, ev, func(tx *eventstore.Tx) error {
		a, err := readAgent(ctx, tx, r.AgentID)
		if err != nil {
			return err
		}
		if r.ExternalID != nil {
			if other, err := projection.SessionByKey(ctx, tx, r.AgentID, *r.ExternalID); err != nil || other != "" {
				return err
			}
		}
		harness := cmp.Or(r.Harness, a.harness)
		if harness == "" {
			return apierror.Invalid("harness",
				"the agent's paddock.yaml names no harness, so the session has to name one")
		}
		if err := defined(cfg, a.config); err != nil {
			return err
		}
		ev.Data = &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
			Harness: harness, Config: cfg, Metadata: meta, ExternalId: r.ExternalID, Cwd: r.Cwd}}}
		if err := tx.Append(ctx, ev); err != nil {
			return err
		}
		return projection.SetSystemPrompt(ctx, tx, r.SessionID, r.SystemPrompt)
	})
}

// CheckSessionEntries refuses a new session's config that turns on or off an entry its agent does not have.
func CheckSessionEntries(ctx context.Context, q projection.Querier, agentID string, l *corev1.LayerConfig) error {
	a, err := readAgent(ctx, q, agentID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return defined(l, a.config)
}

// defined checks that one of the configs has the entry that an enabled-only one switches.
func defined(set *corev1.LayerConfig, below ...proto.Message) error {
	paths, _ := configmerge.Paths(set)
	for _, p := range paths {
		_, only := configmerge.Entry(set, p).(*corev1.EnabledOnlyEntry)
		if only && !slices.ContainsFunc(below, func(c proto.Message) bool { return configmerge.Entry(c, p) != nil }) {
			return apierror.NotFound("%v: %s", agentdir.ErrNoEntry, p)
		}
	}
	return nil
}

func (s *Service) DeleteSession(ctx context.Context, agentID, sessionID, eventID string, r Requester) (int64, error) {
	ev := &corev1.Event{Id: eventID, SessionId: &sessionID, Actor: r.Actor,
		Data: &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{
			SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}}
	return s.append(ctx, agentID, ev, func(tx *eventstore.Tx) error {
		if _, err := liveSession(ctx, tx, agentID, sessionID); err != nil {
			return err
		}
		return tx.Append(ctx, ev)
	})
}

func (s *Service) UpdateSessionConfig(ctx context.Context, agentID, sessionID, eventID string,
	changes map[string]json.RawMessage, r Requester) (int64, error) {
	unset, set, err := configapi.Own(changes)
	if err != nil {
		return 0, apierror.Invalid("body", "%v", err)
	}
	ev := &corev1.Event{Id: eventID, SessionId: &sessionID, Actor: r.Actor}
	return s.append(ctx, agentID, ev, func(tx *eventstore.Tx) error {
		sess, err := liveSession(ctx, tx, agentID, sessionID)
		if err != nil {
			return err
		}
		own := without(sess.Own, unset)
		if err := defined(set, own, sess.Agent); err != nil {
			return err
		}
		own = configmerge.Merge(own, set)
		if err := CheckLayer("", own); err != nil || proto.Equal(sess.Own, own) {
			return err
		}
		ev.Data = configUpdated(sess.Own, own)
		return tx.Append(ctx, ev)
	})
}

func without(own *corev1.LayerConfig, paths []string) *corev1.LayerConfig {
	own = proto.Clone(own).(*corev1.LayerConfig)
	configmerge.Take(own, &corev1.LayerConfig{}, paths...)
	return own
}

// configUpdated names what the files of a skill were before by the skill alone.
func configUpdated(from, to *corev1.LayerConfig) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{
		From: configmerge.WithoutFiles(from), To: to}}}
}

// ResetSessions clears each session's own value at the paths, with one
// session.config.updated for each session that has one.
func (s *Service) ResetSessions(ctx context.Context, tx pgx.Tx, agentID string, paths []string,
	r Requester) ([]*corev1.Event, error) {
	rows, err := tx.Query(ctx, `SELECT session_id, settings FROM gw_sessions WHERE agent_id = $1 AND NOT deleted ORDER BY session_id`, agentID)
	if err != nil {
		return nil, fmt.Errorf("control: read the sessions' own values: %w", err)
	}
	var events []*corev1.Event
	var id string
	own := &corev1.LayerConfig{}
	_, err = pgx.ForEachRow(rows, []any{&id, corejson.Column{Message: own}}, func() error {
		if next := without(own, paths); !proto.Equal(own, next) {
			events = append(events, &corev1.Event{SessionId: proto.String(id), Actor: r.Actor, Data: configUpdated(own, next)})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("control: read the sessions' own values: %w", err)
	}
	return events, nil
}

func (s *Service) UpdateSessionMetadata(ctx context.Context, agentID, sessionID, eventID string,
	changes map[string]*structpb.Value, r Requester) (int64, error) {
	if err := checkChanges(changes); err != nil {
		return 0, err
	}
	ev := &corev1.Event{Id: eventID, SessionId: &sessionID, Actor: r.Actor}
	return s.append(ctx, agentID, ev, func(tx *eventstore.Tx) error {
		sess, err := liveSession(ctx, tx, agentID, sessionID)
		if err != nil {
			return err
		}
		out, err := metadataChanges(sess.Metadata, changes)
		if err != nil || len(out) == 0 {
			return err
		}
		ev.Data = &corev1.EventData{Data: &corev1.EventData_SessionMetadataUpdated{SessionMetadataUpdated: &corev1.SessionMetadataUpdatedData{Changes: out}}}
		return tx.Append(ctx, ev)
	})
}
