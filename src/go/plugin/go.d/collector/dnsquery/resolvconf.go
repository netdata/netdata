// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"bufio"
	"bytes"
	"net/netip"
	"os"
	"slices"
	"strings"
)

const (
	defaultResolvConfPath   = "/etc/resolv.conf"
	systemdResolvConfPath   = "/run/systemd/resolve/resolv.conf"
	systemdStubNameserverIP = "127.0.0.53"
)

// readSystemNameservers returns the nameservers of the host and the file it read them from. When the host uses the
// systemd-resolved stub, it returns the upstream servers of systemd-resolved instead, as Docker does.
func readSystemNameservers() (string, []string, error) {
	bs, err := os.ReadFile(defaultResolvConfPath)
	if err != nil {
		return defaultResolvConfPath, nil, err
	}
	servers := parseResolvConfNameservers(bs)
	if !useSystemdResolvConf(servers) {
		return defaultResolvConfPath, servers, nil
	}

	bs, err = os.ReadFile(systemdResolvConfPath)
	if err != nil {
		return systemdResolvConfPath, nil, err
	}
	return systemdResolvConfPath, parseResolvConfNameservers(bs), nil
}

func useSystemdResolvConf(nameservers []string) bool {
	return len(nameservers) == 1 && nameservers[0] == systemdStubNameserverIP
}

// parseResolvConfNameservers returns the valid nameserver addresses, each once, in file order.
func parseResolvConfNameservers(bs []byte) []string {
	var nameservers []string
	sc := bufio.NewScanner(bytes.NewReader(bs))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		if server := addr.String(); !slices.Contains(nameservers, server) {
			nameservers = append(nameservers, server)
		}
	}
	if err := sc.Err(); err != nil {
		return nil
	}
	return nameservers
}
