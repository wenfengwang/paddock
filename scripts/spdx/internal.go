// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// firstRealID is the time part of an id made on 2026-11-01, before paddock's first deployment. A made-up id carries an
// earlier time, such as agt_01h455vb4pex5vsknk084sn02q.
const firstRealID = "01m6a6ft00"

var (
	projectID = regexp.MustCompile(`\bpaddock-[a-z]+-[0-9]{4,}\b`)
	typedID   = regexp.MustCompile(`\b[a-z]{2,6}_(01[0-9a-hjkmnp-tv-z]{24})\b`)
)

func checkInternal(root string, out io.Writer) (int, error) {
	paths, err := files(root)
	if err != nil {
		return 0, err
	}
	found := 0
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join(root, path))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return found, fmt.Errorf("read %s: %w", path, err)
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		testdata := strings.Contains("/"+path, "/testdata/")
		for i, line := range bytes.Split(data, []byte("\n")) {
			for _, name := range internalNames(string(line), testdata) {
				found++
				fmt.Fprintf(out, "%s:%d: %s\n", path, i+1, name)
			}
		}
	}
	return found, nil
}

func internalNames(line string, testdata bool) []string {
	names := projectID.FindAllString(line, -1)
	if testdata {
		return names
	}
	for _, m := range typedID.FindAllStringSubmatch(line, -1) {
		if m[1][:len(firstRealID)] >= firstRealID {
			names = append(names, m[0])
		}
	}
	return names
}
