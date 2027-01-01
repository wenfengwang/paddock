// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestFixturesRoundTrip(t *testing.T) {
	files, err := filepath.Glob("../../api/fixtures/*/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, file := range files {
		if strings.HasPrefix(filepath.Base(file), "unknown-") {
			continue
		}
		typ := filepath.Base(filepath.Dir(file))
		t.Run(typ+"/"+filepath.Base(file), func(t *testing.T) {
			var mt protoreflect.MessageType
			for _, pkg := range []string{publicPackage, corePackage} {
				if found, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(pkg + "." + typ)); err == nil {
					mt = found
					break
				}
			}
			if mt == nil {
				t.Fatalf("no message named %s", typ)
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			m := mt.New().Interface()
			if err := Unmarshal(bytes.TrimSuffix(want, []byte("\n")), m); err != nil {
				t.Fatal(err)
			}
			got, err := Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(append(got, '\n'), want) {
				t.Errorf("\n got %s\nwant %s", got, want)
			}
		})
	}
}
