// SPDX-License-Identifier: GPL-3.0-or-later

package disk

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/disk"
)

type blockDevice struct {
	id   probe.Device
	name string
}

func discover(root string) (map[uint64]blockDevice, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	disks := make(map[uint64]blockDevice)
	for _, entry := range entries {
		id, err := readDevice(filepath.Join(root, entry.Name()))
		if diskGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("identify disk %s: %w", entry.Name(), err)
		}
		if prev, ok := disks[id.Sequence]; ok {
			return nil, fmt.Errorf("disk sequence %d appeared as both %s and %s", id.Sequence, prev.name, entry.Name())
		}
		disks[id.Sequence] = blockDevice{id: id, name: entry.Name()}
	}
	return disks, nil
}

func readDevice(path string) (probe.Device, error) {
	// Pin the directory so a hotplug cannot pair one device's mq directory
	// with a replacement's uevent at the same path.
	dir, err := os.OpenRoot(path)
	if err != nil {
		return probe.Device{}, err
	}
	defer dir.Close()

	// Bio-based virtual devices do not dispatch blk-mq requests.
	if _, err := dir.Stat("mq"); err != nil {
		return probe.Device{}, err
	}
	data, err := dir.ReadFile("uevent")
	if err != nil {
		return probe.Device{}, err
	}
	return parseUevent(string(data))
}

func diskGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

func parseUevent(data string) (probe.Device, error) {
	// Read all identity fields from one sysfs device event so hotplug cannot
	// pair one disk's number with another disk's sequence.
	var major, minor, sequence string
	for line := range strings.SplitSeq(data, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "MAJOR":
			major = value
		case "MINOR":
			minor = value
		case "DISKSEQ":
			sequence = value
		}
	}
	maj, e1 := strconv.ParseUint(major, 10, 32)
	min, e2 := strconv.ParseUint(minor, 10, 32)
	if e1 != nil || e2 != nil {
		return probe.Device{}, fmt.Errorf("invalid device number %q:%q", major, minor)
	}
	seq, err := strconv.ParseUint(sequence, 10, 64)
	if err != nil || seq == 0 {
		return probe.Device{}, fmt.Errorf("missing or invalid DISKSEQ %q", sequence)
	}
	return probe.Device{Major: uint32(maj), Minor: uint32(min), Sequence: seq}, nil
}
