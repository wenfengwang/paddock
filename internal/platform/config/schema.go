// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

const (
	schemaURL    = "https://api.paddockai.dev/schema/v1/paddock-server.schema.json"
	messageKey   = "x-message"
	kindVariable = "{kind}"
)

//go:embed paddock-server.schema.json
var schemaJSON []byte

var schemaDoc = sync.OnceValue(func() any {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		panic(fmt.Sprintf("paddock-server.schema.json: %v", err))
	}
	return doc
})

func compile(c *jsonschema.Compiler) *jsonschema.Schema {
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(schemaURL, schemaDoc()); err != nil {
		panic(fmt.Sprintf("paddock-server.schema.json: %v", err))
	}
	return c.MustCompile(schemaURL)
}

var fileSchema = sync.OnceValue(func() *jsonschema.Schema {
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	for name, valid := range formats {
		c.RegisterFormat(&jsonschema.Format{Name: name, Validate: func(v any) error {
			if s, ok := v.(string); ok && !valid(s) {
				return errors.New(name)
			}
			return nil
		}})
	}
	return compile(c)
})

func validate(value any, ps *Problems) {
	var ve *jsonschema.ValidationError
	if errors.As(fileSchema().Validate(value), &ve) {
		collect(ve, value, ps)
	}
}

// collect turns the library's errors into lines of ours: the library's own texts show the value, which may be a secret.
func collect(ve *jsonschema.ValidationError, value any, ps *Problems) {
	_, pointer, _ := strings.Cut(ve.SchemaURL, "#/")
	pointer = strings.NewReplacer("~1", "/", "~0", "~").Replace(pointer)
	def, _ := lookup(schemaDoc(), strings.Split(pointer, "/")...).(map[string]any)
	at := func(more ...string) string { return display(value, slices.Concat(ve.InstanceLocation, more)) }
	switch k := ve.ErrorKind.(type) {
	case *kind.Required:
		for _, name := range k.Missing {
			missing := []string{name}
			if only, _ := lookup(def, "properties", name, "required").([]any); len(only) == 1 {
				missing = append(missing, only[0].(string))
			}
			ps.add(at(missing...), "required")
		}
		return
	case *kind.AdditionalProperties:
		for _, name := range k.Properties {
			ps.add(at(name), "unknown key")
		}
		return
	case *kind.PropertyNames:
		// The library gives no usable place for a key's name. The only names with a rule are those of the catalog.
		ps.add("models.catalog."+k.Property, "%s", lookup(schemaDoc(), "$defs", "model_id", messageKey))
		return
	}
	if text, ok := def[messageKey].(string); ok {
		if strings.Contains(text, kindVariable) {
			of := lookup(value, append(slices.Clone(ve.InstanceLocation[:len(ve.InstanceLocation)-1]), "kind")...)
			text = strings.ReplaceAll(text, kindVariable, fmt.Sprint(of))
		}
		ps.add(at(), "%s", text)
		return
	}
	for _, cause := range ve.Causes {
		collect(cause, value, ps)
	}
	if len(ve.Causes) == 0 {
		ps.add(at(), "%s", message(ve.ErrorKind))
	}
}

var typeNames = map[string]string{
	"object": "a mapping", "array": "a list", "string": "a string", "boolean": "true or false", "integer": "a whole number", "number": "a number", "null": "null",
}

func message(k jsonschema.ErrorKind) string {
	switch k := k.(type) {
	case *kind.Type:
		var names []string
		for _, want := range k.Want {
			names = append(names, typeNames[want])
		}
		return "must be " + strings.Join(names, " or ")
	case *kind.Enum:
		if k.Got == "ssh" {
			return "ssh is a project instance only: an SSH instance is one machine for one agent"
		}
		return "must be one of " + strings.Trim(strings.ReplaceAll(fmt.Sprint(k.Want), " ", ", "), "[]")
	case *kind.MinLength:
		if k.Want == 1 {
			return "must not be empty"
		}
		return fmt.Sprintf("must be at least %d characters", k.Want)
	case *kind.MinItems:
		if k.Want == 1 {
			return "must not be empty"
		}
		return fmt.Sprintf("must have at least %d entries", k.Want)
	case *kind.UniqueItems:
		return fmt.Sprintf("entries %d and %d are the same", k.Duplicates[0], k.Duplicates[1])
	case *kind.Minimum:
		return fmt.Sprintf("must be at least %v", k.Want)
	case *kind.Maximum:
		return fmt.Sprintf("must be at most %v", k.Want)
	}
	return "is not valid"
}

// fill gives each key that the file leaves out its default.
func fill(s *jsonschema.Schema, v any) {
	if s.Ref != nil {
		fill(s.Ref, v)
	}
	switch v := v.(type) {
	case map[string]any:
		for name, key := range s.Properties {
			if _, set := v[name]; !set {
				if key.Default != nil {
					v[name] = *key.Default
				} else if section(key) {
					v[name] = map[string]any{}
				}
			}
			fill(key, v[name])
		}
		for _, rule := range s.AllOf {
			if rule.If != nil && rule.If.Validate(v) == nil {
				fill(rule.Then, v)
			}
		}
	case []any:
		for _, item := range v {
			if s.Items2020 != nil {
				fill(s.Items2020, item)
			}
		}
	}
}

func section(s *jsonschema.Schema) bool {
	if s.Ref != nil {
		return section(s.Ref)
	}
	return s.Types != nil && slices.Equal(s.Types.ToStrings(), []string{"object"})
}
