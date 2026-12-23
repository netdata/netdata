// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package consent

import "os"

func trusted(os.FileInfo) bool { return false }
