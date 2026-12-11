//go:build !linux || !cgo || !netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package dnsshm

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

type Writer struct{}

func Open(int) (*Writer, error)          { return nil, errors.ErrUnsupported }
func (*Writer) Publish([]dns.Flow) error { return errors.ErrUnsupported }
func (*Writer) Close()                   {}
