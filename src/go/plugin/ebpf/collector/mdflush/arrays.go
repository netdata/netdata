// SPDX-License-Identifier: GPL-3.0-or-later

package mdflush

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/mdflush"
)

type array struct {
	device probe.Device
	number string
	// An open sysfs attribute pins its inode, including while its name is reused.
	file   *os.File
	info   os.FileInfo
	origin uint64
}

type arraySample struct {
	name, number string
	count        uint64
}

type inventory struct {
	path   string
	open   func() (probe.Reader, error)
	reader probe.Reader
	arrays map[string]*array
}

func (i *inventory) close() {
	closeRetired(i.arrays, nil)
	i.arrays = nil
	if i.reader != nil {
		i.reader.Close()
		i.reader = nil
	}
}

func closeRetired(previous, current map[string]*array) {
	for name, a := range previous {
		if a != current[name] {
			a.file.Close()
		}
	}
}

func (i *inventory) sample(ctx context.Context) ([]arraySample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	next, err := i.discover()
	if err != nil {
		return nil, err
	}
	sample, err := i.read(next)
	if err != nil {
		closeRetired(next, i.arrays)
		// A partial enrollment or retirement must not leak into the next sample.
		i.close()
		return nil, err
	}
	closeRetired(i.arrays, next)
	i.arrays = next
	return sample, ctx.Err()
}

func (i *inventory) read(next map[string]*array) ([]arraySample, error) {
	reused, err := i.prepare(next)
	if err != nil {
		return nil, err
	}
	var confirmedSurvivor bool
	sample := make([]arraySample, 0, len(next))
	for name, current := range next {
		total, err := i.reader.Count(current.device)
		if err != nil {
			return nil, fmt.Errorf("read MD array %s: %w", name, err)
		}
		// Check identity after reading a counter keyed by a reusable device number.
		info, err := os.Stat(current.file.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !os.SameFile(current.info, info) {
			continue
		}
		if current == i.arrays[name] {
			confirmedSurvivor = true
		} else {
			current.origin = total
		}
		sample = append(sample, arraySample{name: name, number: current.number, count: total - current.origin})
	}
	// An array from the previous sample must still exist after discovery to
	// establish that the reused probe belongs to the current MD driver.
	if reused && !confirmedSurvivor {
		return nil, errors.New("all previous MD arrays disappeared during sampling")
	}
	return sample, nil
}

func (i *inventory) prepare(next map[string]*array) (reused bool, err error) {
	var surviving bool
	for name, current := range next {
		if current == i.arrays[name] {
			surviving = true
			break
		}
	}
	// The MD module can unload between polls if none of its disks survive.
	if !surviving && i.reader != nil {
		i.reader.Close()
		i.reader = nil
	}
	if len(next) == 0 {
		return false, nil
	}
	if i.reader == nil {
		reader, err := i.open()
		if err != nil {
			return false, fmt.Errorf("attach MD preflush probe: %w", err)
		}
		i.reader = reader
	} else {
		for name, old := range i.arrays {
			if next[name] != old {
				if err := i.reader.Forget(old.device); err != nil {
					return false, fmt.Errorf("retire MD array %s: %w", name, err)
				}
			}
		}
	}

	return surviving, nil
}

func (i *inventory) discover() (map[string]*array, error) {
	disks, err := os.ReadDir(i.path)
	if err != nil {
		return nil, err
	}
	arrays := make(map[string]*array)
	owners := make(map[probe.Device]string)
	for _, disk := range disks {
		if !strings.HasPrefix(disk.Name(), "md") {
			continue
		}
		dir := filepath.Join(i.path, disk.Name())
		a, err := openArray(dir, i.arrays[disk.Name()])
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENODEV) {
			continue
		}
		if err != nil {
			closeRetired(arrays, i.arrays)
			return nil, fmt.Errorf("identify MD array %s: %w", disk.Name(), err)
		}
		arrays[disk.Name()] = a
		// A sysfs walk can span removal and reuse. Keep the last complete inventory
		// until the next sample so retiring one name cannot delete its successor's counter.
		if other, ok := owners[a.device]; ok {
			closeRetired(arrays, i.arrays)
			return nil, fmt.Errorf("MD device %s appeared as both %s and %s during discovery", a.number, other, disk.Name())
		}
		owners[a.device] = disk.Name()
	}
	return arrays, nil
}

func openArray(dir string, previous *array) (*array, error) {
	if previous != nil {
		info, err := os.Stat(previous.file.Name())
		if err != nil {
			return nil, err
		}
		if os.SameFile(previous.info, info) {
			return previous, nil
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "md")); err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(dir, "dev"))
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		file.Close()
		return nil, err
	}
	number := strings.TrimSpace(string(data))
	major, minor, ok := strings.Cut(number, ":")
	maj, e1 := strconv.ParseUint(major, 10, 32)
	min, e2 := strconv.ParseUint(minor, 10, 32)
	if !ok || e1 != nil || e2 != nil {
		file.Close()
		return nil, fmt.Errorf("invalid device number %q", data)
	}
	return &array{device: probe.Device{Major: uint32(maj), Minor: uint32(min)}, number: number, file: file, info: info}, nil
}
