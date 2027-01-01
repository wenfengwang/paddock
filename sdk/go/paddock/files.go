// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Files reads and writes the files of an agent's sandbox. A path relative
// to the workspace or absolute names any place in the sandbox. Every
// operation but Watch wakes a sleeping sandbox.
type Files struct{ handle }

func newFiles(agent handle) *Files { return &Files{agent} }

// FileListOptions selects a page of a directory listing.
type FileListOptions struct {
	// Path is the directory: relative to the workspace, or absolute. Empty:
	// the workspace.
	Path string
	// Recursive lists every entry under the directory.
	Recursive bool
	ListOptions
}

// ListPage returns one page of a directory's entries.
func (f *Files) ListPage(ctx context.Context, opts FileListOptions) (*FileEntryPage, error) {
	q := opts.query()
	addQuery(q, "path", opts.Path)
	addQuery(q, "recursive", opts.Recursive)
	return call[FileEntryPage](ctx, f.t, request{method: http.MethodGet, path: f.at("files"), query: q}, nil)
}

// List iterates over a directory's entries.
func (f *Files) List(ctx context.Context, opts FileListOptions) iter.Seq2[FileEntry, error] {
	return all(opts.Cursor, func(c Cursor) ([]FileEntry, *Cursor, error) {
		opts.Cursor = c
		p, err := f.ListPage(ctx, opts)
		if err != nil {
			return nil, nil, err
		}
		return p.Data, p.NextCursor, nil
	})
}

// FileRange is a byte range of a file: from a start to an end, or the last
// bytes. ByteRange, ByteRangeFrom and LastBytes make one.
type FileRange struct {
	header string
}

// ByteRange is the bytes from start to end, both included.
func ByteRange(start, end int64) *FileRange {
	return &FileRange{header: "bytes=" + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10)}
}

// ByteRangeFrom is the bytes from start to the end of the file.
func ByteRangeFrom(start int64) *FileRange {
	return &FileRange{header: "bytes=" + strconv.FormatInt(start, 10) + "-"}
}

// LastBytes is the last n bytes of the file.
func LastBytes(n int64) *FileRange {
	return &FileRange{header: "bytes=-" + strconv.FormatInt(n, 10)}
}

// ReadOptions selects what a read returns.
type ReadOptions struct {
	// Range reads one byte range; nil reads the whole file. A range outside
	// the file is 416 range_not_satisfiable.
	Range *FileRange
}

// FileContent is a file read: its bytes, and for a ranged read the range
// served.
type FileContent struct {
	Data []byte
	// Size is the whole file's size.
	Size int64
	// Range is the bytes served, both ends included; nil for a whole read.
	Range *ServedRange
}

// ServedRange is the byte range a ranged read served, both ends included.
type ServedRange struct {
	Start, End int64
}

func rangeHeader(opts ReadOptions) http.Header {
	if opts.Range == nil {
		return nil
	}
	return http.Header{"Range": {opts.Range.header}}
}

func contentOf(body []byte, h http.Header) *FileContent {
	out := &FileContent{Data: body, Size: int64(len(body))}
	var start, end, size int64
	if _, err := fmt.Sscanf(h.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &size); err == nil {
		out.Size, out.Range = size, &ServedRange{Start: start, End: end}
	}
	return out
}

func readContent(ctx context.Context, t *transport, path route, opts ReadOptions) (*FileContent, error) {
	resp, err := t.do(ctx, request{method: http.MethodGet, path: path, header: rangeHeader(opts), long: true})
	if err != nil {
		return nil, err
	}
	return contentOf(resp.body, resp.header), nil
}

func readBytes(ctx context.Context, t *transport, path route) ([]byte, error) {
	file, err := readContent(ctx, t, path, ReadOptions{})
	if err != nil {
		return nil, err
	}
	return file.Data, nil
}

// Read reads a file, or one byte range of it.
func (f *Files) Read(ctx context.Context, path string, opts ReadOptions) (*FileContent, error) {
	return readContent(ctx, f.t, f.at("files").file(path), opts)
}

// ReadStream reads a file, or one byte range of it, as a stream, never
// holding it whole. The caller closes it.
func (f *Files) ReadStream(ctx context.Context, path string, opts ReadOptions) (io.ReadCloser, error) {
	resp, err := f.t.open(ctx, request{method: http.MethodGet, path: f.at("files").file(path), header: rangeHeader(opts)})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Write replaces a file with the bytes of data from its current position,
// creating its parent directories. data is read once; a retry reads it
// again from that position only when it is an io.Seeker.
func (f *Files) Write(ctx context.Context, path string, data io.Reader, opts ...WriteOption) (*FileEntry, error) {
	return call[FileEntry](ctx, f.t, request{method: http.MethodPut, path: f.at("files").file(path), stream: data,
		contentType: "application/octet-stream", long: true, write: collectWrite(opts)}, nil)
}

// Delete deletes a file, or a directory; a directory that is not empty
// needs recursive. A retry's 404 after an unanswered attempt counts as
// done.
func (f *Files) Delete(ctx context.Context, path string, recursive bool, opts ...WriteOption) error {
	q := url.Values{}
	addQuery(q, "recursive", recursive)
	_, err := call[struct{}](ctx, f.t, request{method: http.MethodDelete, path: f.at("files").file(path), query: q,
		retry: retryDelete, write: collectWrite(opts)}, nil)
	return err
}

// file is the route of a file. A ".." in the path is refused here, because
// it could be resolved before the server sees it. A route has no segment
// that is empty or ".", so those of the path are taken out.
func (r route) file(path string) route {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		if s == ".." {
			r.err = inputError("path", "path must not contain ..")
		}
		segments[i] = url.PathEscape(s)
	}
	escaped := strings.Join(segments, "/")
	if strings.HasPrefix(path, "/") {
		escaped = "%2F" + escaped[1:]
	}
	text, err := url.JoinPath(r.text + "/" + escaped)
	return route{text, cmp.Or(r.err, err)}
}

// FileWatchEvent is one frame of a file watch: a resync, after which the
// client reads again what it shows, or one change.
type FileWatchEvent struct {
	Resync bool
	Change *WatchChange
}

// Watch streams the changes to the files under path, relative to the
// workspace or absolute; empty is the workspace. Its first event is a
// resync, and a resync follows every gap, its reconnects included. It
// neither wakes the sandbox nor holds it: on a sleeping sandbox it stays
// silent. It reconnects as a session watch does, and stops on an error a
// reconnect cannot fix, when ctx is cancelled or the loop breaks.
func (f *Files) Watch(ctx context.Context, path string) iter.Seq2[FileWatchEvent, error] {
	return func(yield func(FileWatchEvent, error) bool) {
		q := url.Values{}
		addQuery(q, "path", path)
		f.t.follow(ctx, f.at("file-watch"), func() url.Values { return q }, nil, func(s signal) bool {
			var w FileWatchEvent
			switch {
			case s.err != nil:
				return yield(w, s.err)
			case s.event == nil:
				return true
			case s.event.event == "resync":
				w.Resync = true
			case s.event.event == "change":
				w.Change = new(WatchChange)
				if err := json.Unmarshal(s.event.data, w.Change); err != nil {
					yield(FileWatchEvent{}, fmt.Errorf("paddock: file watch: decode a change: %w", err))
					return false
				}
			default:
				return true
			}
			return yield(w, nil)
		})
	}
}
