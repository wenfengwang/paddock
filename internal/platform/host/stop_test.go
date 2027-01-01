// SPDX-License-Identifier: AGPL-3.0-only

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// worker has a request that waits for goOn and then needs its database and another service.
type worker struct {
	*fake
	deps     Deps
	in, goOn chan struct{}
}

func (k *worker) Register(s *Servers) {
	k.fake.Register(s)
	s.HTTP.Handle("POST /v1/work", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(k.in)
		<-k.goOn
		var one int
		database := k.deps.Pool.QueryRow(r.Context(), "SELECT 1").Scan(&one)
		_, other := k.deps.Runtime.GetDeploymentInstances(r.Context(), &svcv1.GetDeploymentInstancesRequest{})
		fmt.Fprintf(w, "database %v, runtime %v", database, other)
	}))
}

func (k *worker) Stop(ctx context.Context) error {
	return errors.Join(k.fake.Stop(ctx), k.deps.Pool.Ping(ctx))
}

// echo is a runtime whose terminals say what they hear.
type echo struct {
	*fake
	svcv1.UnimplementedRuntimeServer
}

func (e echo) Register(s *Servers) {
	e.fake.Register(s)
	svcv1.RegisterRuntimeServer(s.Internal, e)
}

func (echo) GetDeploymentInstances(context.Context, *svcv1.GetDeploymentInstancesRequest) (*svcv1.GetDeploymentInstancesResponse, error) {
	return &svcv1.GetDeploymentInstancesResponse{}, nil
}

func (echo) AttachPty(st svcv1.Runtime_AttachPtyServer) error {
	ctx, cancel := server.UntilStop(st.Context())
	defer cancel()
	go func() {
		for {
			in, err := st.Recv()
			if err != nil || st.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: in.GetData()}}) != nil {
				return
			}
		}
	}()
	<-ctx.Done()
	return context.Cause(ctx)
}

func TestAStopEndsTheEndlessStreamsAndFinishesEverythingElse(t *testing.T) {
	ev := &events{}
	ls := porttest.Listeners{}
	httpAddr, grpcAddr := ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1")
	api := &worker{fake: newFake("api", ev, "GET /v1/watch"), in: make(chan struct{}), goOn: make(chan struct{})}
	o := process(t, httpAddr, grpcAddr, Part{Name: "api", Build: func(_ context.Context, d Deps) (Service, error) {
		api.deps = d
		return api, nil
	}}, part("runtime", echo{fake: newFake("runtime", ev)}))
	o.Listen, o.Shutdown = ls.Listen, time.Minute
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	base := "http://" + httpAddr
	waitHealthy(t, base)

	conn, err := server.Dial(grpcAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	terminal, err := svcv1.NewRuntimeClient(conn).AttachPty(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	say := func() error {
		if err := terminal.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("ls")}}); err != nil {
			return err
		}
		_, err := terminal.Recv()
		return err
	}
	if err := say(); err != nil {
		t.Fatal(err)
	}
	watch, err := client.Get(base + "/v1/watch?stream=1")
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Body.Close()
	work := make(chan string, 1)
	go func() {
		resp, err := client.Post(base+"/v1/work", "", nil)
		if err != nil {
			work <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		work <- fmt.Sprintf("%d %s", resp.StatusCode, body)
	}()
	<-api.in

	stop()
	if _, err := io.ReadAll(watch.Body); err != nil {
		t.Errorf("the watch did not end cleanly: %v", err)
	}
	for {
		c, err := net.Dial("tcp", httpAddr)
		if err != nil {
			break
		}
		c.Close()
		time.Sleep(time.Millisecond)
	}
	if err := say(); err != nil {
		t.Errorf("the terminal ended before the requests had: %v", err)
	}
	close(api.goOn)
	if got, want := <-work, "200 database <nil>, runtime <nil>"; got != want {
		t.Errorf("the request that was in = %q, want %q", got, want)
	}
	if _, err := terminal.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("the terminal ended with %v, want %v", err, server.ErrStopping)
	}
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	want := []string{"register api", "register runtime", "start api", "start runtime", "stop runtime", "stop api"}
	if got := ev.get(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}
