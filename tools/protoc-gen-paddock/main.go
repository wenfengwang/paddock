// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"io"
	"os"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
)

const (
	openAPIPath    = "api/openapi/paddock.v1.yaml"
	schemaDir      = "api/schema/v1/"
	goTypesPath    = "sdk/go/paddock/types_gen.go"
	goMethodsPath  = "sdk/go/paddock/methods_gen.go"
	goTypesPackage = "paddock"
	tsPath         = "sdk/js/packages/wire/src/gen/"
)

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "protoc-gen-paddock:", err)
		os.Exit(1)
	}
}

func run(in io.Reader, out io.Writer) error {
	data, err := io.ReadAll(in)
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	req := &pluginpb.CodeGeneratorRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		return fmt.Errorf("parse request: %w", err)
	}
	resp := &pluginpb.CodeGeneratorResponse{
		SupportedFeatures: proto.Uint64(uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL)),
	}
	files, err := generate(req)
	if err != nil {
		resp.Error = proto.String(err.Error())
	}
	for _, f := range files {
		resp.File = append(resp.File, &pluginpb.CodeGeneratorResponse_File{
			Name:    proto.String(f.name),
			Content: proto.String(string(f.content)),
		})
	}
	b, err := proto.Marshal(resp)
	if err != nil {
		return fmt.Errorf("write response: %w", err)
	}
	_, err = out.Write(b)
	return err
}

type file struct {
	name    string
	content []byte
}

func generate(req *pluginpb.CodeGeneratorRequest) ([]file, error) {
	m, err := newModel(req.GetProtoFile())
	if err != nil {
		return nil, err
	}
	doc, err := m.openAPI()
	if err != nil {
		return nil, err
	}
	yml, err := encodeYAML(doc)
	if err != nil {
		return nil, err
	}
	out := []file{{name: openAPIPath, content: yml}}
	schemas, err := m.jsonSchemas()
	if err != nil {
		return nil, err
	}
	out = append(out, schemas...)
	goSrc, err := m.goTypes()
	if err != nil {
		return nil, err
	}
	methods, err := m.goMethods()
	if err != nil {
		return nil, err
	}
	client, server, err := m.tsMethods()
	if err != nil {
		return nil, err
	}
	return append(out, file{goTypesPath, goSrc}, file{goMethodsPath, methods}, file{tsPath + "methods.ts", client}, file{tsPath + "server.ts", server}), nil
}
