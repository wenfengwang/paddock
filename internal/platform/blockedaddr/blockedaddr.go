// SPDX-License-Identifier: AGPL-3.0-only

// Package blockedaddr has the addresses that nobody's setting opens: a cloud's
// metadata service and the host itself.
package blockedaddr

import "net/netip"

var Always = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("100.100.100.200/32"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("fd20:ce::254/128"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("::/128"),
}
