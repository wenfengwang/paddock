// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"net"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

func TestInstanceAddr(t *testing.T) {
	ipnet := func(s string) *net.IPNet {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return n
	}
	addrs := []net.Addr{ipnet("127.0.0.1/8"), ipnet("::1/128"), ipnet("fe80::1/64"), ipnet("10.0.0.5/24"), ipnet("10.0.1.5/24")}
	if got, err := instanceAddr(addrs, ":9090"); err != nil || got != "10.0.0.5:9090" {
		t.Fatalf("instanceAddr = %q, %v", got, err)
	}
	if got, err := instanceAddr([]net.Addr{ipnet("2001:db8::5/64")}, "0.0.0.0:9191"); err != nil || got != "[2001:db8::5]:9191" {
		t.Fatalf("instanceAddr = %q, %v", got, err)
	}
	if _, err := instanceAddr(addrs[:3], ":9090"); err == nil || !strings.Contains(err.Error(), "gateway.instance_addr") {
		t.Fatalf("only loopback: %v", err)
	}
}

func TestComputeDefaults(t *testing.T) {
	f := &config.File{Gateway: config.Gateway{InstanceAddr: "10.9.9.9:9090"}}
	if err := ComputeDefaults(f); err != nil || f.Gateway.InstanceAddr != "10.9.9.9:9090" {
		t.Fatalf("the address that the file gives: %q, %v", f.Gateway.InstanceAddr, err)
	}
}
