// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import "testing"

func TestAddressesOfTheDeploymentsNetwork(t *testing.T) {
	for refused, addresses := range map[bool][]string{
		true: {
			"10.0.0.1", "172.31.255.255", "192.168.0.1", "169.254.169.254", "0.0.0.0",
			"[::]", "[fd00::1]", "[fe80::1%eth0]", "[2001::1]", "[::ffff:10.0.0.1]", "[::ffff:0.0.0.0]",
			"[2002:a00:1::]", "[2002:a00:1::%eth0]", "[64:ff9b::a00:1]", "[64:ff9b::a9fe:a9fe]", "[64:ff9b:1:a00:0:100::]",
		},
		false: {
			"127.0.0.1", "[::1]", "8.8.8.8", "172.32.0.1", "[2606:4700::1111]", "[2001:4860:4860::8888]",
			"[::ffff:8.8.8.8]", "[2002:808:808::]", "[64:ff9b::808:808]", "[64:ff9b:1:808:8:800::]",
		},
	} {
		for _, address := range addresses {
			if err := publicOrLoopback("tcp", address+":443", nil); (err == ErrPrivate) != refused || !refused && err != nil {
				t.Errorf("%s: %v, want it refused: %v", address, err, refused)
			}
		}
	}
}
