// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// noDevicesOutput is what dmsetup prints, instead of a status line, on a host without device-mapper devices.
const noDevicesOutput = "No devices found"

// cacheState is the state of a cache device, as the kernel reports it.
type cacheState string

const (
	stateReadWrite  cacheState = "read_write"  // metadata mode rw
	stateReadOnly   cacheState = "read_only"   // metadata mode ro, after a failed metadata operation
	stateNeedsCheck cacheState = "needs_check" // the metadata must be checked and repaired offline
	stateFail       cacheState = "fail"        // fail mode: no further I/O is permitted
	stateError      cacheState = "error"       // the kernel could not read the metadata
)

// cacheStates are the states of the state chart.
var cacheStates = []string{
	string(stateReadWrite),
	string(stateReadOnly),
	string(stateNeedsCheck),
	string(stateFail),
	string(stateError),
}

// cacheDevice is the status of one dm-cache device. Fields and units are those of the kernel's status line:
// https://docs.kernel.org/admin-guide/device-mapper/cache.html#status
type cacheDevice struct {
	name  string
	state cacheState // empty when the status line does not end with the metadata mode and the needs_check flag

	metadataBlockSectors int64 // size of a metadata block, in 512-byte sectors
	metadataUsedBlocks   int64
	metadataTotalBlocks  int64
	cacheBlockSectors    int64 // size of a cache block, in 512-byte sectors
	cacheUsedBlocks      int64
	cacheTotalBlocks     int64

	readHits    int64
	readMisses  int64
	writeHits   int64
	writeMisses int64
	demotions   int64 // cache blocks moved out of the cache
	promotions  int64 // blocks moved into the cache
	dirtyBlocks int64 // cache blocks not yet written to the origin device
}

// hasCounters reports whether the kernel printed the counters: it does not for a failed cache.
func (d *cacheDevice) hasCounters() bool {
	return d.state != stateFail && d.state != stateError
}

// parseCacheStatus parses the output of `dmsetup status --target cache`, one line per device, into devices by name.
func parseCacheStatus(output []byte) (map[string]*cacheDevice, error) {
	devices := make(map[string]*cacheDevice)
	sc := bufio.NewScanner(bytes.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == noDevicesOutput {
			continue
		}
		dev, err := parseCacheStatusLine(line)
		if err != nil {
			return nil, err
		}
		devices[dev.name] = dev
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read output: %w", err)
	}
	return devices, nil
}

// parseCacheStatusLine parses the status of one device:
//
//	<name>: <start> <length> cache <metadata block size> <used>/<total metadata blocks>
//	<cache block size> <used>/<total cache blocks> <read hits> <read misses> <write hits> <write misses>
//	<demotions> <promotions> <dirty> ... <metadata mode> <needs_check>
func parseCacheStatusLine(line string) (*cacheDevice, error) {
	fields := strings.Fields(line)
	name, ok := strings.CutSuffix(fields[0], ":")
	if !ok {
		return nil, fmt.Errorf("unexpected line %q", line)
	}

	// The kernel reports a cache in fail mode, or one whose metadata it cannot read, with one word.
	if len(fields) == 5 {
		switch fields[4] {
		case "Fail":
			return &cacheDevice{
				name:  name,
				state: stateFail,
			}, nil
		case "Error":
			return &cacheDevice{
				name:  name,
				state: stateError,
			}, nil
		}
	}
	if len(fields) < 15 {
		return nil, fmt.Errorf("device %q: want at least 15 fields, got %d", name, len(fields))
	}

	p := statusFields{
		fields: fields,
	}
	dev := &cacheDevice{
		name:  name,
		state: metadataState(fields),
	}
	dev.metadataBlockSectors = p.int(4, "metadata block size")
	dev.metadataUsedBlocks, dev.metadataTotalBlocks = p.usedTotal(5, "metadata blocks")
	dev.cacheBlockSectors = p.int(6, "cache block size")
	dev.cacheUsedBlocks, dev.cacheTotalBlocks = p.usedTotal(7, "cache blocks")
	dev.readHits = p.int(8, "read hits")
	dev.readMisses = p.int(9, "read misses")
	dev.writeHits = p.int(10, "write hits")
	dev.writeMisses = p.int(11, "write misses")
	dev.demotions = p.int(12, "demotions")
	dev.promotions = p.int(13, "promotions")
	dev.dirtyBlocks = p.int(14, "dirty blocks")
	if p.err != nil {
		return nil, fmt.Errorf("device %q: %w", name, p.err)
	}
	return dev, nil
}

// metadataState reads the last two fields of a status line: the metadata mode (rw or ro) and the needs_check flag
// (needs_check or -).
func metadataState(fields []string) cacheState {
	n := len(fields)
	if n < 17 {
		return ""
	}
	mode, needsCheck := fields[n-2], fields[n-1]
	switch {
	case mode != "rw" && mode != "ro":
		return ""
	case needsCheck == "needs_check":
		return stateNeedsCheck
	case needsCheck != "-":
		return ""
	case mode == "ro":
		return stateReadOnly
	default:
		return stateReadWrite
	}
}

// statusFields reads the numbers of a status line and keeps the first error.
type statusFields struct {
	fields []string
	err    error
}

func (s *statusFields) int(i int, field string) int64 {
	if s.err != nil {
		return 0
	}
	v, err := strconv.ParseInt(s.fields[i], 10, 64)
	if err != nil {
		s.err = fmt.Errorf("%s: %w", field, err)
	}
	return v
}

// usedTotal reads a "<used>/<total>" field.
func (s *statusFields) usedTotal(i int, field string) (int64, int64) {
	if s.err != nil {
		return 0, 0
	}
	usedText, totalText, ok := strings.Cut(s.fields[i], "/")
	if !ok {
		s.err = fmt.Errorf("%s: want <used>/<total>, got %q", field, s.fields[i])
		return 0, 0
	}
	used, err := strconv.ParseInt(usedText, 10, 64)
	if err != nil {
		s.err = fmt.Errorf("%s: %w", field, err)
		return 0, 0
	}
	total, err := strconv.ParseInt(totalText, 10, 64)
	if err != nil {
		s.err = fmt.Errorf("%s: %w", field, err)
		return 0, 0
	}
	return used, total
}
