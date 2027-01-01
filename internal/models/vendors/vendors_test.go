// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"net/netip"
	"testing"
)

func TestAddressesOfTheDeploymentsNetwork(t *testing.T) {
	for _, c := range []struct {
		addresses        []string
		private, blocked bool
	}{
		{[]string{
			"10.0.0.1", "172.31.255.255", "192.168.0.1", "fd00::1", "::ffff:10.0.0.1",
			"2002:a00:1::", "2002:a00:1::%eth0", "64:ff9b::a00:1", "64:ff9b:1:a00:0:100::",
		}, true, false},
		{[]string{
			"169.254.169.254", "0.0.0.0", "::", "fe80::1%eth0", "2001::1", "::ffff:0.0.0.0", "::ffff:169.254.169.254",
			"64:ff9b::a9fe:a9fe", "fd00:ec2::254", "fd20:ce::254", "100.100.100.200",
		}, true, true},
		{[]string{
			"127.0.0.1", "::1", "8.8.8.8", "172.32.0.1", "2606:4700::1111", "2001:4860:4860::8888",
			"::ffff:8.8.8.8", "2002:808:808::", "64:ff9b::808:808", "64:ff9b:1:808:8:800::",
		}, false, false},
	} {
		for _, address := range c.addresses {
			ip := destination(netip.MustParseAddr(address))
			if err := publicOrLoopback(ip); (err == ErrPrivate) != c.private {
				t.Errorf("%s for a project: %v, want it refused: %v", address, err, c.private)
			}
			if err := unblocked(ip); (err == ErrBlocked) != c.blocked {
				t.Errorf("%s for the deployment: %v, want it refused: %v", address, err, c.blocked)
			}
		}
	}
}
