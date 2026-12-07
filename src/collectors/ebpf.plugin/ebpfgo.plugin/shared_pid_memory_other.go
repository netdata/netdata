//go:build !linux || !cgo

package main

import "github.com/netdata/netdata/src/collectors/ebpf.plugin/ebpfgo.plugin/libbpfloader"

type SharedPidMemoryPublisher struct{}

func NewSharedPidMemoryPublisher(_, _ string, total uint32, _ uint32) (*SharedPidMemoryPublisher, error) {
	_ = total
	return nil, libbpfloader.ErrDisabled
}

func (p *SharedPidMemoryPublisher) Publish(entries []ebpfPidStat, _ uint32) (int, error) {
	_ = entries
	return 0, libbpfloader.ErrDisabled
}

func (p *SharedPidMemoryPublisher) Close() {
	// No shared memory or semaphore resources are opened on non-Unix builds.
	// The publisher is intentionally a no-op here.
}
