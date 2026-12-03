// SPDX-License-Identifier: GPL-3.0-or-later

package irq

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type deviceTime struct {
	number      uint32
	handlers    string
	nanoseconds uint64
}

type deviceIRQ struct {
	descriptor   string
	handlers     string
	actionsKnown bool
	origin       uint64
	last         uint64
	measured     bool
}

type deviceInventory struct {
	path        string
	sysfsPath   string
	irqs        map[uint32]deviceIRQ
	interrupted bool
}

// sample joins a complete kernel map read with the local host's IRQ inventory.
// A key absent from the inventory is eligible for pruning after sysfs confirms
// its descriptor has disappeared.
func (i *deviceInventory) sample(raw map[uint32]uint64) (devices []deviceTime, stale []uint32, err error) {
	path := i.path
	if path == "" {
		path = "/proc/interrupts"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		i.interrupted = true
		return nil, nil, err
	}
	next, err := parseDeviceIRQs(string(data))
	if err != nil {
		i.interrupted = true
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}

	var missing []uint32
	for number, total := range raw {
		current, found := next[number]
		if !found {
			missing = append(missing, number)
			continue
		}

		previous := i.irqs[number]
		rebase := i.interrupted || !previous.measured || total < previous.last
		descriptorChanged := previous.descriptor != current.descriptor
		if !rebase && !descriptorChanged && previous.actionsKnown {
			current.handlers = previous.handlers
			current.actionsKnown = true
		} else {
			current.handlers, current.actionsKnown = i.readDeviceActions(number)
		}
		identityChanged := descriptorChanged &&
			!slices.Equal(strings.Fields(previous.descriptor), strings.Fields(current.descriptor))
		actionsChanged := previous.actionsKnown && current.actionsKnown && previous.handlers != current.handlers
		if rebase || identityChanged || actionsChanged {
			// A total can include activity from an earlier owner of this IRQ.
			current.origin = total
		} else {
			current.origin = previous.origin
		}
		current.last = total
		current.measured = true
		next[number] = current
		devices = append(devices, deviceTime{
			number:      number,
			handlers:    current.handlers,
			nanoseconds: total - current.origin,
		})
	}

	i.irqs = next
	i.interrupted = false
	return devices, i.retiredDevices(missing), nil
}

func (i *deviceInventory) readDeviceActions(number uint32) (string, bool) {
	name := strconv.FormatUint(uint64(number), 10)
	data, err := os.ReadFile(filepath.Join(i.sysfsIRQPath(), name, "actions"))
	if err != nil {
		return "", false
	}
	if len(data) == 0 {
		return "", true
	}
	// Linux emits one newline after the list if it fits in the sysfs buffer.
	handlers, complete := strings.CutSuffix(string(data), "\n")
	if !complete {
		return "", false
	}
	return handlers, true
}

func (i *deviceInventory) sysfsIRQPath() string {
	if i.sysfsPath == "" {
		return "/sys/kernel/irq"
	}
	return i.sysfsPath
}

func (i *deviceInventory) retiredDevices(missing []uint32) []uint32 {
	if len(missing) == 0 {
		return nil
	}
	root, err := os.OpenRoot(i.sysfsIRQPath())
	if err != nil {
		return nil
	}
	defer root.Close()

	// Linux omits live hidden descriptors, including ARM64 IPIs, from the
	// numeric proc rows. Check only the omitted keys against the open directory.
	retired := missing[:0]
	for _, number := range missing {
		name := strconv.FormatUint(uint64(number), 10)
		if _, err := root.Lstat(name); errors.Is(err, os.ErrNotExist) {
			retired = append(retired, number)
		}
	}
	return retired
}

func parseDeviceIRQs(data string) (map[uint32]deviceIRQ, error) {
	header, rows, hasHeader := strings.Cut(data, "\n")
	if !hasHeader || !strings.HasSuffix(data, "\n") {
		return nil, fmt.Errorf("incomplete interrupt inventory")
	}
	cpus := strings.Fields(header)
	if len(cpus) == 0 {
		return nil, fmt.Errorf("missing interrupt CPU header")
	}
	var lastCPU uint64
	for index, cpu := range cpus {
		number, ok := strings.CutPrefix(cpu, "CPU")
		value, err := strconv.ParseUint(number, 10, 32)
		if !ok || err != nil || (index > 0 && value <= lastCPU) {
			return nil, fmt.Errorf("invalid interrupt CPU header")
		}
		lastCPU = value
	}

	irqs := make(map[uint32]deviceIRQ)
	lineNumber := 1
	for row := range strings.SplitSeq(rows, "\n") {
		lineNumber++
		if strings.TrimSpace(row) == "" {
			continue
		}
		label, rest, ok := strings.Cut(row, ":")
		label = strings.TrimSpace(label)
		if !ok || label == "" {
			return nil, fmt.Errorf("invalid interrupt label on line %d", lineNumber)
		}
		if isIRQVectorLabel(label) {
			// Architecture vectors may have a single global counter.
			counter, _ := splitIRQCounter(rest)
			if _, err := strconv.ParseUint(counter, 10, 64); err != nil {
				return nil, fmt.Errorf("invalid IRQ vector counter on line %d", lineNumber)
			}
			continue
		}
		value, err := strconv.ParseUint(label, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid device IRQ on line %d", lineNumber)
		}
		number := uint32(value)
		if _, exists := irqs[number]; exists {
			return nil, fmt.Errorf("duplicate device IRQ %d on line %d", number, lineNumber)
		}
		for range cpus {
			var counter string
			counter, rest = splitIRQCounter(rest)
			if _, err := strconv.ParseUint(counter, 10, 64); err != nil {
				return nil, fmt.Errorf("invalid device IRQ %d counter on line %d", number, lineNumber)
			}
		}
		// Preserve the full descriptor and its layout to detect changes inside
		// an action name, even if its normalized words stay the same.
		descriptor := strings.TrimLeft(rest, " \t")
		if descriptor == "" {
			return nil, fmt.Errorf("incomplete device IRQ %d on line %d", number, lineNumber)
		}
		irqs[number] = deviceIRQ{descriptor: descriptor}
	}
	return irqs, nil
}

func splitIRQCounter(row string) (counter, rest string) {
	row = strings.TrimLeft(row, " \t")
	end := strings.IndexAny(row, " \t")
	if end < 0 {
		return row, ""
	}
	return row[:end], row[end:]
}

func isIRQVectorLabel(label string) bool {
	// ARM64 emits its global IRQ error counter as "Err".
	if label == "Err" {
		return true
	}
	if label[0] < 'A' || label[0] > 'Z' {
		return false
	}
	for _, c := range label[1:] {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
