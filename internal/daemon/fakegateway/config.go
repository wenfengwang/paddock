// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway

import (
	"slices"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
)

// Layer is a session's own config with whole entries. An entry with nothing but a name and its switch only switches.
func Layer(c *corev1.Config) *corev1.LayerConfig {
	own := &corev1.LayerConfig{}
	b, err := corejson.Marshal(c)
	if err == nil {
		err = corejson.Unmarshal(b, own)
	}
	if err != nil {
		panic(err)
	}
	return own
}

// Change is one setting that the harness had not as the config says.
type Change struct {
	Change string          `json:"change"`
	From   *structpb.Value `json:"from"`
	To     *structpb.Value `json:"to"`
	Action string          `json:"action"`
	Error  *string         `json:"error,omitempty"`
}

var settings = []string{"model", "smallModel", "effort", "speed", "permissionMode", "rules", "env", "mcpServers", "marketplaces", "plugins", "skills"}

// Changes are the settings that an applied config changed or that the harness refused, in the order of their fields.
func Changes(d *corev1.SessionConfigAppliedData) []Change {
	config := fields(d.GetConfig())
	paths := map[string]bool{}
	for path := range d.GetHad() {
		paths[path] = true
	}
	for path := range d.GetRefused() {
		paths[path] = true
	}
	var out []Change
	for path := range paths {
		had, read := d.GetHad()[path]
		c := Change{Change: path, Action: "changed", From: had, To: at(config, path)}
		if path == "env" && read {
			to := map[string]*structpb.Value{}
			for name := range had.GetStructValue().GetFields() {
				if to[name] = at(c.To.GetStructValue().GetFields(), name); to[name].GetStringValue() == "" {
					to[name] = structpb.NewNullValue()
				}
			}
			c.To = structpb.NewStructValue(&structpb.Struct{Fields: to})
		}
		switch {
		case !read:
			c.From = structpb.NewNullValue()
		case none(c.To):
			c.Action = "removed"
		case none(had):
			c.Action = "added"
		}
		if why, refused := d.GetRefused()[path]; refused {
			c.Error = proto.String(why)
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Change) int {
		x, _, _ := strings.Cut(a.Change, ".")
		y, _, _ := strings.Cut(b.Change, ".")
		if x != y {
			return slices.Index(settings, x) - slices.Index(settings, y)
		}
		return strings.Compare(a.Change, b.Change)
	})
	return out
}

func fields(c *corev1.Config) map[string]*structpb.Value {
	b, err := corejson.Marshal(c)
	out := &structpb.Struct{}
	if err == nil {
		err = out.UnmarshalJSON(b)
	}
	if err != nil {
		panic(err)
	}
	return out.GetFields()
}

func at(config map[string]*structpb.Value, path string) *structpb.Value {
	list, name, entry := strings.Cut(path, ".")
	v := config[list]
	if entry {
		v = nil
		for _, e := range config[list].GetListValue().GetValues() {
			if e.GetStructValue().GetFields()["name"].GetStringValue() == name {
				v = e
			}
		}
	}
	if v == nil {
		return structpb.NewNullValue()
	}
	return v
}

// none says that a value is null, or a set of variables that are all null.
func none(v *structpb.Value) bool {
	if vars, ok := v.GetKind().(*structpb.Value_StructValue); ok {
		for _, v := range vars.StructValue.GetFields() {
			if !none(v) {
				return false
			}
		}
		return true
	}
	_, null := v.GetKind().(*structpb.Value_NullValue)
	return null
}
