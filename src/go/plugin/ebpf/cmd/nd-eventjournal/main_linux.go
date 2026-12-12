// SPDX-License-Identifier: GPL-3.0-or-later

// Command nd-eventjournal runs an isolated journal consumer for a Netdata plugin.
package main

import (
	"fmt"
	"os"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "ebpf-dns" {
		fmt.Fprintln(os.Stderr, "usage: nd-eventjournal ebpf-dns")
		os.Exit(2)
	}
	if err := dnshistory.ServeCompanion(dns.ServeHistoryQueries); err != nil {
		os.Exit(1)
	}
}
