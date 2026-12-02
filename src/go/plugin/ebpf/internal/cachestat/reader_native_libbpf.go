// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package cachestat

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"

type pidMapReader struct {
	*pidmap.Reader[Snapshot]
	*reader
}

func openProbes(targets [4]probe, collectPIDs bool) (Reader, error) {
	selectNativePrograms(&targets, collectPIDs)
	r, countsFD, err := openReader(targets, collectPIDs)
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
