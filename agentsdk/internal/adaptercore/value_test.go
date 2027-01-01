// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"encoding/json"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func TestValue(t *testing.T) {
	if v := Value(json.RawMessage(`{"a":["\ud83d",1]}`)); v.GetStructValue().Fields["a"].GetListValue().Values[0].GetStringValue() != "\ufffd" {
		t.Errorf("half a character is %v", v)
	}
	for _, raw := range []string{"null", "", "{"} {
		if v := Value(json.RawMessage(raw)); v != nil {
			t.Errorf("Value(%q) = %v", raw, v)
		}
	}
	q := &corev1.Question{}
	if err := Decode(json.RawMessage(`{"id":"q","prompt":"\ud83d?","header":null,"freeText":true,"more":1}`), q); err != nil || q.Prompt != "\ufffd?" || !q.FreeText || q.Header != nil {
		t.Errorf("Decode = %v, %v", q, err)
	}
	for _, raw := range []string{"{", `{"id":1}`} {
		if err := Decode(json.RawMessage(raw), q); err == nil {
			t.Errorf("Decode(%q) = nil", raw)
		}
	}
}
