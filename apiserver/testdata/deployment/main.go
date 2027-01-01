package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/apiserver"
)

type plugin struct {
	read apiserver.DeploymentUsageReader
}

func (p *plugin) SetDeploymentUsageReader(read apiserver.DeploymentUsageReader) {
	if p.read != nil {
		panic("deployment usage reader already installed")
	}
	p.read = read
}

func (plugin) Authenticate(_ context.Context, credential string) (apiserver.Identity, error) {
	if credential != os.Getenv("DEPLOYMENT_CREDENTIAL") {
		return apiserver.Identity{}, apiserver.ErrUnauthenticated
	}
	return apiserver.Identity{ID: "ci", Name: "CI"}, nil
}

func (plugin) Allow(_ context.Context, r apiserver.Request) (bool, string, error) {
	switch r.Action {
	case apiserver.AgentsSend, apiserver.TemplatesWrite:
		return false, "", nil
	}
	return r.Project == os.Getenv("DEPLOYMENT_PROJECT"), "", nil
}

func (p plugin) Projects(ctx context.Context, _ apiserver.Identity) (apiserver.Projects, error) {
	end := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	_, err := p.read(ctx, []string{os.Getenv("DEPLOYMENT_PROJECT")}, end.Add(-time.Hour), end)
	return apiserver.Projects{All: true}, err
}

func main() {
	config := flag.String("config", "/etc/paddock/paddock-server.yaml", "")
	flag.Parse()
	cfg, err := apiserver.LoadConfig(*config)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Plugin = &plugin{}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := apiserver.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
