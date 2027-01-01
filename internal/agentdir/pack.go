// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

const MaxArchive = 25 << 20

func Pack(t Tree) ([]byte, error) {
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	w := tar.NewWriter(gz)
	for _, f := range t.Files() {
		content, err := t.Read(f.Path)
		if err != nil {
			return nil, fmt.Errorf("agentdir: pack %s: %w", f.Path, err)
		}
		h := &tar.Header{Name: f.Path, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
		switch f.Mode {
		case ModeFile:
		case ModeExecutable:
			h.Mode = 0o755
		case ModeLink:
			h.Typeflag, h.Linkname, h.Size, content = tar.TypeSymlink, string(content), 0, nil
		default:
			return nil, fmt.Errorf("agentdir: pack %s: mode %o is not a file's", f.Path, f.Mode)
		}
		if err := w.WriteHeader(h); err != nil {
			return nil, fmt.Errorf("agentdir: pack %s: %w", f.Path, err)
		}
		if _, err := w.Write(content); err != nil {
			return nil, fmt.Errorf("agentdir: pack %s: %w", f.Path, err)
		}
	}
	if err := errors.Join(w.Close(), gz.Close()); err != nil {
		return nil, fmt.Errorf("agentdir: pack: %w", err)
	}
	if n := buf.Len(); n > MaxArchive {
		big := slices.MaxFunc(t.Files(), func(a, b File) int { return cmp.Compare(a.Size, b.Size) })
		return nil, fmt.Errorf("The template is %s when it is packed, more than the %s it may be. Its largest file is %s, %s. Take out what is not needed.", size(int64(n)), size(MaxArchive), quote(big.Path), size(big.Size))
	}
	return buf.Bytes(), nil
}

const maxTar = MaxBytes + MaxFiles*(4<<10)

func Unpack(data []byte) (Tree, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("The bundle is not a gzip tar: %w.", err)
	}
	tooLarge := fmt.Errorf("The bundle unpacks to more than %s, which is what a template may have.", size(MaxBytes))
	m := memory{content: map[string][]byte{}}
	left := &io.LimitedReader{R: gz, N: maxTar}
	r := tar.NewReader(left)
	var total int64
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if left.N <= 0 {
			return nil, tooLarge
		}
		if err != nil {
			return nil, fmt.Errorf("The bundle is not a gzip tar: %w.", err)
		}
		f := File{Path: strings.TrimPrefix(h.Name, "./"), Mode: ModeFile, Size: h.Size}
		var content []byte
		switch h.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
			if total += h.Size; total > MaxBytes {
				return nil, tooLarge
			}
			if h.Mode&0o100 != 0 {
				f.Mode = ModeExecutable
			}
			if content, err = io.ReadAll(r); err != nil {
				return nil, fmt.Errorf("The bundle is cut off in %s: %w.", quote(f.Path), err)
			}
		case tar.TypeSymlink:
			f.Mode, f.Size, content = ModeLink, int64(len(h.Linkname)), []byte(h.Linkname)
		default:
			return nil, fmt.Errorf("%s in the bundle is neither a file nor a symbolic link. Leave it out.", quote(f.Path))
		}
		if len(m.files) == MaxFiles {
			return nil, fmt.Errorf("The bundle has more than %s files, which is what a template may have.", count(MaxFiles))
		}
		if _, twice := m.content[f.Path]; twice {
			return nil, fmt.Errorf("The bundle has %s twice.", quote(f.Path))
		}
		m.files, m.content[f.Path] = append(m.files, f), content
	}
	sortFiles(m.files)
	problems, err := checkTree(indexOf(m))
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(limited(problems), "\n"))
	}
	return m, nil
}

func Digest(t Tree) (string, error) {
	h := sha256.New()
	for _, f := range t.Files() {
		content, err := t.Read(f.Path)
		if err != nil {
			return "", fmt.Errorf("agentdir: digest %s: %w", f.Path, err)
		}
		fmt.Fprintf(h, "%o %x %s\x00", f.Mode, sha256.Sum256(content), f.Path)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
