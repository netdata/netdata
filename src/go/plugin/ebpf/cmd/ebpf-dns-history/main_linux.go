// SPDX-License-Identifier: GPL-3.0-or-later

// Command ebpf-dns-history owns the development plugin's DNS journal.
package main

import (
	"os"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
)

func main() {
	if err := dnshistory.ServeCompanion(dns.ServeHistoryQueries); err != nil {
		os.Exit(1)
	}
}
