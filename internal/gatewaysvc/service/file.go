// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
)

// Part is the gateway in a process. The file has the addresses of c.
func Part(c Config) host.Part {
	return host.Part{Name: Name, Build: func(ctx context.Context, d host.Deps) (host.Service, error) {
		f := d.File
		c.Address, c.PublicURL = f.Gateway.InstanceAddr, f.Deployment.PublicURL
		return New(ctx, Deps{Pool: d.Pool, Api: d.Api, Runtime: d.Runtime, RuntimeKeys: f.Keys.RuntimeVerifier(),
			Log: d.Log}, c)
	}}
}

func ComputeDefaults(f *config.File) error {
	if f.Gateway.InstanceAddr != "" {
		return nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return fmt.Errorf("gateway.instance_addr: list the host's addresses: %w", err)
	}
	f.Gateway.InstanceAddr, err = instanceAddr(addrs, f.Gateway.Listen.GRPC)
	return err
}

func instanceAddr(addrs []net.Addr, listen string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("gateway.listen.grpc: %w", err)
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() || n.IP.IsUnspecified() {
			continue
		}
		return net.JoinHostPort(n.IP.String(), port), nil
	}
	return "", errors.New("gateway.instance_addr: the host has no non-loopback IP address to compute it from; set it")
}
