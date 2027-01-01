// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"slices"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

var Harnesses = []string{"claude-code", "codex", "pi", "native"}

const (
	MaxMetadataKey   = 128
	MaxMetadataBytes = 16 << 10
)

func checkHarness(field, h string) error {
	if !slices.Contains(Harnesses, h) {
		return apierror.Invalid(field, "want one of %v, got %q", Harnesses, h)
	}
	return nil
}

// CheckLayer checks a session's own config, which stands at a place in its request.
func CheckLayer(at string, l *corev1.LayerConfig) error {
	if _, err := configmerge.Paths(l); err != nil {
		return apierror.Invalid(cmp.Or(strings.TrimSuffix(at, "."), "body"), "%v", err)
	}
	c := configmerge.Merge(&corev1.Config{}, l)
	if c.Model != nil && *c.Model == "" {
		return apierror.Invalid(at+"model", "an empty model")
	}
	if c.SmallModel != nil && *c.SmallModel == "" {
		return apierror.Invalid(at+"smallModel", "an empty model")
	}
	if c.AskUserTimeout != nil && *c.AskUserTimeout < 1 {
		return apierror.Invalid(at+"askUserTimeout", "want a number of seconds of 1 or more, got %d", *c.AskUserTimeout)
	}
	return nil
}

func checkKeys(field string, m map[string]*structpb.Value) error {
	for k := range m {
		if k == "" || len(k) > MaxMetadataKey {
			return apierror.Invalid(field, "a key must be 1 to %d bytes, got %d", MaxMetadataKey, len(k))
		}
	}
	return nil
}

func CheckMetadata(field string, m *structpb.Struct) error {
	if err := checkKeys(field, m.GetFields()); err != nil {
		return err
	}
	b, err := corejson.Marshal(m)
	if err != nil {
		return apierror.Invalid(field, "%v", err)
	}
	if len(b) > MaxMetadataBytes {
		return apierror.TooLarge("the metadata is %d bytes encoded, more than %d", len(b), MaxMetadataBytes)
	}
	return nil
}

func checkChanges(changes map[string]*structpb.Value) error {
	if len(changes) == 0 {
		return apierror.Invalid("metadata", "no metadata key to change")
	}
	return checkKeys("metadata", changes)
}

func metadataChanges(cur *structpb.Struct, changes map[string]*structpb.Value) (map[string]*corev1.FieldChange, error) {
	next := proto.Clone(cur).(*structpb.Struct)
	if next.Fields == nil {
		next.Fields = map[string]*structpb.Value{}
	}
	out := map[string]*corev1.FieldChange{}
	for k, to := range changes {
		if _, null := to.GetKind().(*structpb.Value_NullValue); to == nil || to.GetKind() == nil || null {
			to = structpb.NewNullValue()
			delete(next.Fields, k)
		} else {
			next.Fields[k] = to
		}
		from := cur.GetFields()[k]
		if from == nil {
			from = structpb.NewNullValue()
		}
		if proto.Equal(from, to) {
			continue
		}
		out[k] = &corev1.FieldChange{From: from, To: to}
	}
	if err := CheckMetadata("metadata", next); err != nil {
		return nil, err
	}
	return out, nil
}
