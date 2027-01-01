// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"errors"
	"io"
	"sync"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type runtime struct {
	svcv1.UnimplementedRuntimeServer
	mu     sync.Mutex
	files  map[string][]byte
	state  string
	wakes  int
	writes int
	fail   codes.Code
	block  chan struct{}
	held   int // streams that wait for block
}

func (r *runtime) wake() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.fail == codes.ResourceExhausted:
		st, _ := status.New(r.fail, "injected").WithDetails(&errdetails.ErrorInfo{Reason: sandboxerr.ReasonNoSpace})
		return st.Err()
	case r.fail != codes.OK:
		return status.Error(r.fail, "injected")
	case r.state == "lost":
		return status.Error(codes.FailedPrecondition, "the sandbox is lost")
	case r.state == "asleep":
		r.state = "awake"
		r.wakes++
	}
	return nil
}

func (r *runtime) GetSandboxStates(_ context.Context, req *svcv1.GetSandboxStatesRequest) (*svcv1.GetSandboxStatesResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := &svcv1.GetSandboxStatesResponse{States: map[string]string{}}
	for _, id := range req.GetAgentIds() {
		out.States[id] = r.state
	}
	return out, nil
}

func (r *runtime) WriteFile(stream grpc.ClientStreamingServer[svcv1.WriteFileRequest, svcv1.WriteFileResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if !first.GetHeader().GetWhole() {
		return status.Error(codes.InvalidArgument, "an attachment is written whole")
	}
	if err := r.wake(); err != nil {
		return err
	}
	r.mu.Lock()
	block := r.block
	if block != nil {
		r.held++
	}
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	var data []byte
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		data = append(data, m.GetData()...)
	}
	r.mu.Lock()
	r.files[first.GetHeader().GetPath()] = data
	r.writes++
	r.mu.Unlock()
	return stream.SendAndClose(&svcv1.WriteFileResponse{})
}

func (r *runtime) ReadFile(req *svcv1.ReadFileRequest, stream grpc.ServerStreamingServer[svcv1.ReadFileChunk]) error {
	if err := r.wake(); err != nil {
		return err
	}
	r.mu.Lock()
	data, ok := r.files[req.GetPath()]
	r.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "no such file")
	}
	return stream.Send(&svcv1.ReadFileChunk{Entry: &svcv1.FileEntry{Path: req.GetPath(), Size: int64(len(data))}, Data: data})
}

func (r *runtime) snapshot() (files map[string][]byte, wakes, writes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	files = map[string][]byte{}
	for k, v := range r.files {
		files[k] = v
	}
	return files, r.wakes, r.writes
}
