// SPDX-License-Identifier: GPL-3.0-or-later

// Package irq reads host interrupt handler times.
package irq

type Snapshot struct {
	// Vectors contains the cumulative nanoseconds for each attached vector.
	Vectors map[string]uint64
	// Devices contains cumulative nanoseconds by observed hardware IRQ number.
	Devices map[uint32]uint64
	// DroppedDeviceSamples counts handlers whose IRQ could not enter the bounded map.
	DroppedDeviceSamples uint64
}

type Reader interface {
	Read() (Snapshot, error)
	Close()
}

type HardReader interface {
	Reader
	// PruneDevices releases observed map keys absent from a successful IRQ inventory.
	PruneDevices([]uint32) error
}
