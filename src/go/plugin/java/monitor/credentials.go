// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var errMixedCredentials = errors.New("mixed process credentials are unsupported")

func credentials(status string) (uid, gid uint32, err error) {
	seen := 0
	mixed := false
	for _, line := range strings.Split(status, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || (f[0] != "Uid:" && f[0] != "Gid:") {
			continue
		}
		if len(f) != 5 {
			return 0, 0, fmt.Errorf("invalid credentials")
		}
		var ids [4]uint32
		for i, v := range f[1:] {
			id, e := strconv.ParseUint(v, 10, 32)
			if e != nil {
				return 0, 0, e
			}
			ids[i] = uint32(id)
		}
		for _, id := range ids {
			if id != ids[1] {
				mixed = true
			}
		}
		if f[0] == "Uid:" {
			uid = ids[1]
			seen |= 1
		} else {
			gid = ids[1]
			seen |= 2
		}
	}
	if seen != 3 {
		return 0, 0, fmt.Errorf("missing credentials")
	}
	if mixed {
		return uid, gid, errMixedCredentials
	}
	return uid, gid, nil
}
