// SPDX-License-Identifier: AGPL-3.0-only

package host

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/logging"
	"github.com/wenfengwang/paddock/internal/platform/pgdb"
	"github.com/wenfengwang/paddock/internal/platform/server"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// Service is one of the parts of a process. Its requests and streams have ended when Stop ends what it does by itself.
type Service interface {
	Register(s *Servers)
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// Drainer is a service with something to do at a stop while every service still answers.
type Drainer interface {
	Drain(ctx context.Context) error
}

// Every is a loop for a service that does something at once and then after each interval.
func Every(interval time.Duration, log *slog.Logger, what string,
	do func(context.Context) error) func(context.Context) {
	return func(ctx context.Context) {
		for tick := time.Tick(interval); ; {
			if err := do(ctx); err != nil && ctx.Err() == nil {
				log.ErrorContext(ctx, what, "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick:
			}
		}
	}
}

type Servers struct {
	HTTP     Router
	Internal grpc.ServiceRegistrar
	Daemon   grpc.ServiceRegistrar
	Health   func(name string, check func(context.Context) error)
}

// Part is a service of a process, and how it is made.
type Part struct {
	Name  string
	Build func(ctx context.Context, d Deps) (Service, error)
}

// Deps is what a process gives each of its services: a log and a pool of its own, and the others.
type Deps struct {
	File      *config.File
	Log       *slog.Logger
	Pool      *pgxpool.Pool
	Api       svcv1.ApiClient
	Gateway   svcv1.GatewayClient
	Sandboxes svcv1.SandboxesClient
	Runtime   svcv1.RuntimeClient
}

type Options struct {
	File *config.File
	// Role is what the file is read for. Its warnings go to the log.
	Role  config.Role
	Parts []Part
	Log   *slog.Logger
	// PartLog is the log of a part, where it is not the one of the process.
	PartLog func(name string) *slog.Logger
	Listen  func(network, addr string) (net.Listener, error)
	HTTP    string
	// GRPC is where the other processes of a deployment reach these services, which ask nobody for a credential.
	GRPC string
	// Daemon is where the daemons connect.
	Daemon   string
	Shutdown time.Duration
	// Finish names the HTTP requests of a process that fails when its stop
	// has to cut some. Without a name the stop cuts them and succeeds.
	Finish string
	Nonce  string
}

const (
	defaultShutdown = 10 * time.Second
	stopWithin      = 5 * time.Second
)

// Main is the program of one service of a hosted deployment.
func Main(name string, role config.Role, run func(ctx context.Context, f *config.File, log *slog.Logger) error) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	path := fs.String("config", config.HostedPath, "the deployment's "+config.FileName)
	_ = fs.Parse(os.Args[1:])
	f, err := config.Load(*path, role)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(2)
	}
	log := logging.New(os.Stderr, name, f.Deployment.LogLevel)
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = run(ctx, f, log)
	stop()
	if err != nil {
		log.Error("exiting", "error", err.Error())
		os.Exit(1)
	}
	log.Info("stopped")
}

// Run builds the parts of a process, serves them until ctx ends, and stops them from the outside in (263 §2.4).
func Run(ctx context.Context, o Options) error {
	f := o.File
	for _, w := range f.Warnings(o.Role) {
		o.Log.Warn(w)
	}
	inside := bufconn.Listen(256 << 10)
	var conns [3]*grpc.ClientConn
	for i, addr := range []string{f.API.InternalAddr, f.Gateway.InternalAddr, f.Runtime.InternalAddr} {
		var opts []grpc.DialOption
		if addr == "" { // it is a part of this process
			addr = "passthrough:///inside"
			opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return inside.DialContext(ctx) }))
		}
		conn, err := server.Dial(addr, opts...)
		if err != nil {
			return err
		}
		defer conn.Close()
		conns[i] = conn
	}
	deps := Deps{
		File:      f,
		Log:       o.Log,
		Api:       svcv1.NewApiClient(conns[0]),
		Gateway:   svcv1.NewGatewayClient(conns[1]),
		Sandboxes: svcv1.NewSandboxesClient(conns[1]),
		Runtime:   svcv1.NewRuntimeClient(conns[2]),
	}

	life := context.WithoutCancel(ctx)
	streams, endStreams := context.WithCancel(life)
	defer endStreams()
	links, endLinks := context.WithCancel(life)
	defer endLinks()
	base, interrupt := context.WithCancelCause(server.WithStop(life, streams))
	defer interrupt(nil)

	internal, daemon := server.NewGRPCServer(o.Log, server.Stoppable(links)), server.NewGRPCServer(o.Log, server.Stoppable(links))
	routes := &web{mux: http.NewServeMux(), nonce: o.Nonce, checks: map[string][]check{}}
	var services []Service
	for _, p := range o.Parts {
		d := deps
		if o.PartLog != nil {
			d.Log = o.PartLog(p.Name)
		}
		var err error
		if d.Pool, err = pgdb.OpenPool(ctx, f.Database.URL.Value()); err != nil {
			return err
		}
		defer d.Pool.Close()
		svc, err := p.Build(ctx, d)
		if err != nil {
			return err
		}
		svc.Register(&Servers{
			HTTP:     router{routes.mux, p.Name, d.Log},
			Internal: internal,
			Daemon:   daemon,
			Health:   routes.health(p.Name),
		})
		services = append(services, svc)
	}

	srv := &http.Server{
		Handler:           routes.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
	}
	listen := o.Listen
	if listen == nil {
		listen = net.Listen
	}
	failed := make(chan error, 3)
	var serving []func()
	for _, l := range []struct {
		kind, addr string
		serve      func(net.Listener) error
	}{
		{"http", o.HTTP, srv.Serve},
		{"grpc", o.GRPC, internal.Serve},
		{"grpc", o.Daemon, daemon.Serve},
	} {
		if l.addr == "" {
			continue
		}
		ln, err := listen("tcp", l.addr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", l.addr, err)
		}
		defer ln.Close()
		o.Log.Info("listening", "addr", l.kind+" "+ln.Addr().String())
		serving = append(serving, func() {
			err := l.serve(ln)
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, grpc.ErrServerStopped) {
				failed <- fmt.Errorf("serve %s %s: %w", l.kind, ln.Addr(), err)
			}
		})
	}
	go internal.Serve(inside)
	for _, serve := range serving {
		go serve()
	}

	var errs []error
	for i, svc := range services {
		if err := svc.Start(ctx); err != nil {
			errs, services = append(errs, fmt.Errorf("start %s: %w", o.Parts[i].Name, err)), services[:i]
			break
		}
	}
	if errs == nil {
		select {
		case <-ctx.Done():
		case err := <-failed:
			errs = append(errs, err)
		}
	}

	o.Log.Info("shutting down")
	budget := cmp.Or(o.Shutdown, defaultShutdown)
	until := time.Now().Add(budget)
	requests, cancel := context.WithDeadline(life, until)
	defer cancel()
	for i, svc := range slices.Backward(services) {
		if d, ok := svc.(Drainer); ok {
			if err := d.Drain(requests); err != nil {
				errs = append(errs, fmt.Errorf("drain %s: %w", o.Parts[i].Name, err))
			}
		}
	}
	endStreams()
	if err := finishRequests(requests, srv, min(5*time.Second, budget/4), interrupt); err != nil && o.Finish != "" {
		errs = append(errs, fmt.Errorf("%s %w", o.Finish, err))
	}
	endLinks()
	finishCalls(requests, internal, daemon)
	last, cancel := context.WithDeadline(life, until.Add(stopWithin))
	defer cancel()
	for i, svc := range slices.Backward(services) {
		if err := svc.Stop(last); err != nil {
			errs = append(errs, fmt.Errorf("stop %s: %w", o.Parts[i].Name, err))
		}
	}
	return errors.Join(errs...)
}

// finishRequests lets the requests end by themselves until only the reserve is left of ctx. Then it ends their
// contexts, with http.ErrServerClosed as the cause, and waits for what they still have to do.
func finishRequests(ctx context.Context, srv *http.Server, reserve time.Duration, end context.CancelCauseFunc) error {
	deadline, _ := ctx.Deadline()
	drain, cancel := context.WithDeadline(ctx, deadline.Add(-reserve))
	defer cancel()
	err := srv.Shutdown(drain)
	if err == nil {
		return nil
	}
	end(http.ErrServerClosed)
	if late := srv.Shutdown(ctx); late != nil {
		return fmt.Errorf("cleanup: %w", late)
	}
	return fmt.Errorf("drain: %w", err)
}

func finishCalls(ctx context.Context, servers ...*grpc.Server) {
	var calls sync.WaitGroup
	for _, s := range servers {
		calls.Go(s.GracefulStop)
	}
	ended := make(chan struct{})
	go func() {
		calls.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
		for _, s := range servers {
			s.Stop()
		}
	}
}
