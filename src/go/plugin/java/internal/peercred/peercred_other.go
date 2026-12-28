// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package peercred

import (
	"errors"
)

func New() (Lookup, error) {
	return nil, errors.New("connection owners are available only on Linux")
}
