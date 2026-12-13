// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package disk

import "errors"

func kernelBootID() (string, error) {
	return "", errors.New("reading the kernel boot ID requires Linux")
}
