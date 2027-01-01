// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"encoding/json"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Value is what a harness wrote as a value of the log, and nil for null and for what is no JSON.
func Value(raw json.RawMessage) *structpb.Value {
	var v any
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return nil
	}
	out, _ := structpb.NewValue(v)
	return out
}

// Decode reads what a harness wrote into a message of the log. protojson alone refuses half of a surrogate pair.
func Decode(raw json.RawMessage, m proto.Message) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	raw, _ = json.Marshal(v)
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, m)
}

// Wide is a number as the log has it.
func Wide(n *int) *int64 {
	if n == nil {
		return nil
	}
	wide := int64(*n)
	return &wide
}
