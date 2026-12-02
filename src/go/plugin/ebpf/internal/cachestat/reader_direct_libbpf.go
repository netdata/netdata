// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package cachestat

// #include "reader_libbpf.h"
import "C"

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"

type pidMapReader struct {
	*pidmap.Reader[Snapshot]
	*reader
}

func openDirectProbes(targets [4]probe, collectPIDs bool) (Reader, error) {
	if !selectDirectPrograms(&targets, collectPIDs) {
		return nil, nil
	}
	mode := C.enum_nd_cachestat_mode(C.ND_CACHESTAT_DIRECT_HOST)
	if collectPIDs {
		mode = C.ND_CACHESTAT_DIRECT_PID
	}
	r, countsFD, err := openReader(targets, mode)
	if err != nil {
		return nil, err
	}
	if collectPIDs {
		return &pidMapReader{Reader: pidmap.NewReader(countsFD, "cstat_pid_map", pidCounters), reader: r}, nil
	}
	return r, nil
}

func pidCounters(counts pidmap.Counters) Snapshot {
	return snapshotFromCounters(counts[:])
}

func (r *pidMapReader) Close() {
	r.Reader.Close()
	r.reader.Close()
}
