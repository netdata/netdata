// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package taskidentity

import "errors"

func Read(uint32, uint32) Stat {
	return Stat{Err: errors.New("per-PID activity requires Linux")}
}

func PublicationTime() (uint64, error) {
	return 0, errors.New("per-PID activity requires Linux")
}

func EventTime() (uint64, error) {
	return 0, errors.New("per-PID activity requires Linux")
}
