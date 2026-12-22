// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"bufio"
	"bytes"
	"net/netip"
	"os"
)

/*
Lease file format: https://kb.isc.org/docs/en/isc-dhcp-44-manual-pages-dhcpdleases

dhcpd appends a new declaration every time a lease changes, so the last declaration of an address is the current one.
A DHCPv4 server and a DHCPv6 server are separate dhcpd processes, each with its own lease file.

DHCPv4 leases:
  lease ip-address {
    statements...
  }

DHCPv6 leases (non-temporary and temporary addresses):
  ia-na IAID_DUID {
    cltt date;
    iaaddr ipv6-address {
      statements...
    }
  }
  ia-ta IAID_DUID {
    cltt date;
    iaaddr ipv6-address {
      statements...
    }
  }

Delegated DHCPv6 prefixes (ia-pd with iaprefix) are not counted.
*/

type leaseEntry struct {
	addr         netip.Addr
	bindingState string
}

func (l leaseEntry) isAddrValid() bool     { return l.addr.IsValid() }
func (l leaseEntry) hasBindingState() bool { return l.bindingState != "" }

func parseDHCPdLeasesFile(filepath string) ([]leaseEntry, error) {
	f, err := os.Open(filepath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	leasesSet := make(map[string]leaseEntry)
	l := leaseEntry{}
	sc := bufio.NewScanner(f)

	for sc.Scan() {
		bs := bytes.TrimSpace(sc.Bytes())
		switch {
		case !l.isAddrValid() && bytes.HasPrefix(bs, []byte("lease")):
			// "lease 192.168.0.1 {" => "192.168.0.1"
			l.addr, _ = netip.ParseAddr(statementValue(bs, "lease ", " {"))
		case !l.isAddrValid() && bytes.HasPrefix(bs, []byte("iaaddr")):
			// "iaaddr 1985:470:1f0b:c9a::001 {" =>  "1985:470:1f0b:c9a::001"
			l.addr, _ = netip.ParseAddr(statementValue(bs, "iaaddr ", " {"))
		case l.isAddrValid() && !l.hasBindingState() && bytes.HasPrefix(bs, []byte("binding state")):
			// "binding state active;" => "active"
			l.bindingState = statementValue(bs, "binding state ", ";")
		case bytes.HasPrefix(bs, []byte("}")):
			if l.isAddrValid() && l.hasBindingState() {
				leasesSet[l.addr.String()] = l
			}
			l = leaseEntry{}
		}
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(leasesSet) == 0 {
		return nil, nil
	}

	leases := make([]leaseEntry, 0, len(leasesSet))
	for _, l := range leasesSet {
		leases = append(leases, l)
	}
	return leases, nil
}

// statementValue returns an empty string for an incomplete line, which the end of the file can have.
func statementValue(line []byte, prefix, suffix string) string {
	value, ok := bytes.CutPrefix(line, []byte(prefix))
	if !ok {
		return ""
	}
	value, ok = bytes.CutSuffix(value, []byte(suffix))
	if !ok {
		return ""
	}
	return string(value)
}
