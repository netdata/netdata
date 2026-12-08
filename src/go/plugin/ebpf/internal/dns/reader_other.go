// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package dns

import (
	"errors"
	"fmt"
	"runtime"
)

type Reader struct{}

func Open() (*Reader, error) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return nil, fmt.Errorf("dns requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return nil, errors.New("dns requires cgo and the netdata_ebpf_libbpf build tag")
}

func (*Reader) Pump() error {
	return errors.New("DNS reader is unavailable")
}

func (*Reader) Snapshot() (Snapshot, error) {
	return Snapshot{}, errors.New("DNS reader is unavailable")
}

func (*Reader) SetHistorySink(func(Event), func(HistoryCheckpoint)) {}

func (*Reader) Close() {}
