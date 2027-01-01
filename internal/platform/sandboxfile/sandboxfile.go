// SPDX-License-Identifier: AGPL-3.0-only

// Package sandboxfile writes files into the sandbox of an agent.
package sandboxfile

import (
	"cmp"
	"context"
	"errors"
	"io"

	"google.golang.org/grpc"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const piece = 256 << 10

// File is a file on its way. It is complete when Close has returned; until then the end of its context breaks it off.
type File struct {
	Size    int64
	stream  grpc.ClientStreamingClient[svcv1.WriteFileRequest, svcv1.WriteFileResponse]
	refused func(error) error
}

// Send begins a file and sends it all of body. Nothing is asked of the sandbox before body has begun. What the
// caller is told of an error of the sandbox is up to refused.
func Send(ctx context.Context, rt svcv1.RuntimeClient, to *svcv1.WriteFileHeader, body io.Reader,
	refused func(error) error) (*File, error) {
	var f *File
	for buf := make([]byte, piece); ; {
		n, err := io.ReadFull(body, buf)
		over := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !over {
			return nil, err
		}
		if f == nil {
			f = &File{refused: refused}
			if f.stream, err = rt.WriteFile(ctx); err != nil {
				return nil, refused(err)
			}
			if err := f.send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: to}}); err != nil {
				return nil, err
			}
		}
		f.Size += int64(n)
		if err := f.send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: buf[:n]}}); err != nil || over {
			return f, err
		}
	}
}

func (f *File) send(r *svcv1.WriteFileRequest) error {
	if err := f.stream.Send(r); err != nil {
		return cmp.Or(f.Close(), err)
	}
	return nil
}

func (f *File) Close() error {
	if _, err := f.stream.CloseAndRecv(); err != nil {
		return f.refused(err)
	}
	return nil
}
