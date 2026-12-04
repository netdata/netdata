// SPDX-License-Identifier: GPL-3.0-or-later

// Package mdflush reads Linux MD preflush request counters.
package mdflush

// Device identifies a whole MD block device by kernel major and minor number.
type Device struct {
	Major, Minor uint32
}

// Reader owns one probe attachment and its counters. Its owner serializes calls.
type Reader interface {
	// Count enrolls the device if necessary and returns its cumulative count.
	Count(Device) (uint64, error)
	// Forget removes the device and stops counting its requests.
	Forget(Device) error
	// Close detaches the probe. It may be called more than once.
	Close()
}
