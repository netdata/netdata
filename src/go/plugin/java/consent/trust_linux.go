// SPDX-License-Identifier: GPL-3.0-or-later

package consent

import (
	"os"
	"syscall"
)

func trusted(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0 && info.Mode().IsRegular() && info.Mode().Perm()&0022 == 0
}
