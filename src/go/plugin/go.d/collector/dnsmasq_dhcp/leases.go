// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"bufio"
	"context"
	"io"
	"net/netip"
	"strings"
)

// readLeases returns the leased addresses of a Dnsmasq lease file. A lease line has five fields: expiry time, MAC
// address (IAID for DHCPv6), IP address, host name and client ID. Other lines, such as the server DUID, are skipped:
//
//	1560300536 08:00:27:61:3c:ee 2.2.2.3 debian8 *
//	duid 00:01:00:01:24:90:cf:5b:08:00:27:61:2e:2c
//	1560300414 660684014 1234::20b * 00:01:00:01:24:90:cf:a3:08:00:27:61:3c:ee
func readLeases(ctx context.Context, r io.Reader) ([]netip.Addr, error) {
	var addrs []netip.Addr
	sc := bufio.NewScanner(r)

	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		fields := strings.Fields(sc.Text())
		if len(fields) != 5 {
			continue
		}

		addr, err := netip.ParseAddr(fields[2])
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}

	return addrs, sc.Err()
}
