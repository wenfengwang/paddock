// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"

	apiservice "github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/atomicfile"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/models"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/logging"
	"github.com/wenfengwang/paddock/internal/platform/pgembed"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

const DefaultHost = "127.0.0.1"

type Options struct {
	Home             string
	Config           string
	InstallHarnesses bool
	Getenv           func(string) string
	Stdout           io.Writer
	Listen           func(network, addr string) (net.Listener, error)
	Sandbox          sandbox.Provider
	Postgres         *pgembed.Release

	timings timings
}

type timings struct {
	idleSleep   time.Duration
	gateway     gwservice.Timings
	runtime     rtlifecycle.Timings
	runtimeTick time.Duration
	shutdown    time.Duration
}

func Run(ctx context.Context, o Options) (err error) {
	home, err := ResolveHome(o.Home)
	if err != nil {
		return err
	}
	o.Config = cmp.Or(o.Config, home.ConfigFile())
	lock, err := home.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	_ = os.Remove(home.ErrorFile())
	defer func() {
		if err != nil {
			_ = atomicfile.Write(home.ErrorFile(), strings.NewReader(err.Error()+"\n"), 0o600)
		}
	}()
	if _, err := EnsureConfig(o.Config); err != nil {
		return err
	}
	st := state{Nonce: rand.Text(), ConfigSHA256: fileHash(o.Config)}
	if st.Config, err = filepath.Abs(o.Config); err != nil {
		return err
	}
	f, err := config.Load(o.Config, config.RoleServer)
	if err != nil {
		return err
	}
	st.BaseURL = BaseURL(f.Server.Listen.HTTP)
	if err := home.write(st); err != nil {
		return err
	}
	defer os.Remove(home.StateFile())

	logFile := &lumberjack.Logger{Filename: home.ServerLog(), MaxSize: 50, MaxBackups: 1}
	defer logFile.Close()
	root := logging.NewRoot(io.MultiWriter(o.Stdout, logFile), f.Deployment.LogLevel)
	log := root.With("service", "server")
	defer func() {
		if err != nil {
			log.Error("exiting", "error", err.Error())
		} else {
			log.Info("stopped")
		}
	}()

	if pg := home.postgres(f, o.Postgres); pg != nil {
		if err := pg.Install(ctx); err != nil {
			return err
		}
		if err := pg.Start(); err != nil {
			return err
		}
		defer func() {
			if serr := pg.Stop(); serr != nil {
				log.Warn("postgres stop", "error", serr.Error())
			}
		}()
		log.Info("postgres started", "addr", pg.Addr(), "data", pg.DataDir())
		if err := f.Database.URL.UnmarshalText([]byte(pg.URL())); err != nil {
			return err
		}
	}
	for _, w := range warnings(f, o.Config) {
		log.Warn(w)
	}

	if o.InstallHarnesses {
		log.Info("installing the harnesses that the home lacks", "dir", home.Harnesses())
		installed, warnings := home.InstallHarnesses(ctx, o.Getenv("PATH"))
		for _, w := range warnings {
			log.Warn(w)
		}
		for _, h := range installed {
			log.Info("harness installed", "cli", h.CLI, "version", h.Version)
		}
	}

	if d := o.timings.idleSleep; d > 0 {
		for i := range f.Sandbox.Providers {
			f.Sandbox.Providers[i].IdleSleepSeconds = int(d / time.Second)
		}
	}
	repositories := home.Repositories()
	if err := errors.Join(os.RemoveAll(repositories), os.MkdirAll(repositories, 0o700)); err != nil {
		return fmt.Errorf("empty the cache of the agents' repositories: %w", err)
	}
	plugin, err := authz.DefaultPlugin(f.Keys.DeploymentSecret.Value())
	if err != nil {
		return err
	}
	sandboxes, err := o.sandboxes(home, f)
	if err != nil {
		return err
	}
	machine, sleeps := sandboxes.(*local.Provider)
	release := daemonrelease.Current(f.Runtime.DaemonReleasesURL, f.Gateway.DaemonReleaseVersion)
	listen := f.Server.Listen
	err = host.Run(ctx, host.Options{
		File: f, Log: log, PartLog: func(name string) *slog.Logger { return root.With("service", name) },
		Listen: o.Listen, HTTP: listen.HTTP, Daemon: listen.GRPC,
		Shutdown: cmp.Or(o.timings.shutdown, localShutdown), Nonce: st.Nonce,
		Parts: []host.Part{
			apiservice.Part(plugin, home.ensureLocalProject),
			gwservice.Part(gwservice.Config{Timings: o.timings.gateway, Repositories: repositories, DaemonRelease: release}),
			rtservice.Part(rtservice.Config{
				Tick: o.timings.runtimeTick, Timings: o.timings.runtime, SleepOnShutdown: sleeps,
			}, sandboxes),
			models.Part("/models"),
		},
	})
	if sleeps {
		err = errors.Join(err, pauseLocal(machine, home, log))
	}
	return err
}

// sandboxes runs the sandboxes of this machine. It is nil when the file has no provider of that kind.
func (o Options) sandboxes(home Home, f *config.File) (sandbox.Provider, error) {
	isLocal := func(in config.SandboxProvider) bool { return in.Kind == config.SandboxLocal }
	if !slices.ContainsFunc(f.Sandbox.Providers, isLocal) {
		return nil, nil
	}
	if o.Sandbox != nil {
		return o.Sandbox, nil
	}
	path := o.Getenv("PATH")
	daemon, err := local.FindDaemon(o.Getenv, path)
	if err != nil {
		return nil, fmt.Errorf("local sandbox provider: %w", err)
	}
	dirs := home.installer(path).PathDirs(home.InstalledHarnesses())
	p, err := local.New(local.Config{Home: home.Dir, Daemon: daemon, PathDirs: dirs})
	if err != nil {
		return nil, fmt.Errorf("local sandbox provider: %w", err)
	}
	return p, nil
}

func pauseLocal(p *local.Provider, home Home, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), localSweep)
	defer cancel()
	running, err := local.Running(home.Dir)
	if err != nil {
		return fmt.Errorf("pause the local sandboxes: %w", err)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(running))
	for i, id := range running {
		log.Warn("a local sandbox still runs after the shutdown; pausing it", "sandbox_id", id)
		wg.Go(func() {
			if err := p.Pause(ctx, id); err != nil {
				errs[i] = fmt.Errorf("pause the local sandbox %s: %w", id, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func BaseURL(listen string) string { return "http://" + dialAddr(listen) }

func dialAddr(listen string) string {
	host, port, _ := net.SplitHostPort(listen)
	return net.JoinHostPort(DialHost(host), port)
}

func DialHost(host string) string {
	ip := net.ParseIP(host)
	if host == "" || host == "localhost" || ip != nil && (ip.IsUnspecified() || ip.IsLoopback()) {
		return DefaultHost
	}
	return host
}

// postgres is the embedded PostgreSQL, or nil when the file names a database of its own.
func (h Home) postgres(f *config.File, release *pgembed.Release) *pgembed.Server {
	if f.Database.URL.Set() {
		return nil
	}
	return &pgembed.Server{Dir: h.Postgres(), Release: *cmp.Or(release, &pgembed.Pinned), Port: f.Database.Embedded.Port,
		Password: f.Database.Embedded.Password.Value(), LogPath: h.PostgresLog()}
}
