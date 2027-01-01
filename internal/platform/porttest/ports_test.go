// SPDX-License-Identifier: AGPL-3.0-only

package porttest

import (
	"fmt"
	"net"
	"testing"
)

func TestListenerHandoff(t *testing.T) {
	ls := Listeners{}
	addr := ls.Bind(t, "127.0.0.1")
	original := ls[addr]
	if ln, err := net.Listen("tcp", addr); err == nil {
		ln.Close()
		t.Fatal("the address was free before handoff")
	}
	if ln, err := ls.Listen("tcp", addr); err != nil || ln != original {
		t.Fatalf("handoff: %v, %v", ln, err)
	}
	if _, err := ls.Listen("tcp", addr); err == nil {
		t.Fatal("the same listener was handed off twice")
	}
}

func TestLeaseSurvivesChildRestart(t *testing.T) {
	var addr string
	t.Run("child", func(t *testing.T) {
		addr = fmt.Sprintf("127.0.0.1:%d", Port(t))
		for range 2 {
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			ln.Close()
			if lease, err := net.ListenPacket("udp4", addr); err == nil {
				lease.Close()
				t.Fatal("lease available while the fixture is still running")
			}
		}
	})
	lease, err := net.ListenPacket("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
}
