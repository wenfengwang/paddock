// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"google.golang.org/protobuf/reflect/protoreflect"
)

const schemaBaseURL = "https://api.paddockai.dev/schema/v1/"

func schemaFile(pkg protoreflect.FullName) string {
	return string(pkg) + ".schema.json"
}

func (m *model) jsonSchemas() ([]file, error) {
	var out []file
	for _, pkg := range []protoreflect.FullName{corePackage, publicPackage} {
		ref := func(md protoreflect.MessageDescriptor) string {
			p := md.ParentFile().Package()
			if p == pkg {
				return "#/$defs/" + string(md.Name())
			}
			return schemaFile(p) + "#/$defs/" + string(md.Name())
		}
		defs := newObj()
		for _, md := range m.components {
			if md.ParentFile().Package() != pkg {
				continue
			}
			if err := m.schemas(defs, ref, jsonSchemaDialect, md); err != nil {
				return nil, err
			}
		}
		sortObj(defs)
		doc := newObj().
			set("$schema", "https://json-schema.org/draft/2020-12/schema").
			set("$id", schemaBaseURL+schemaFile(pkg)).
			set("$defs", defs)
		b, err := encodeJSON(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, file{name: schemaDir + schemaFile(pkg), content: b})
	}
	return out, nil
}
