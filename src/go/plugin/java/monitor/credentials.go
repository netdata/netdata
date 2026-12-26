// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"strconv"
	"strings"
)

var errMixedCredentials = errors.New("mixed process credentials are unsupported")

// parseCredentials returns the effective IDs from a procfs status file. It also
// returns them with errMixedCredentials when the real, effective, saved and
// filesystem IDs differ.
func parseCredentials(status string) (uid, gid uint32, err error) {
	var hasUID, hasGID, mixed bool
	for line := range strings.SplitSeq(status, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || (f[0] != "Uid:" && f[0] != "Gid:") {
			continue
		}
		id, same, err := parseIDs(f[1:])
		if err != nil {
			return 0, 0, err
		}
		mixed = mixed || !same
		if f[0] == "Uid:" {
			uid, hasUID = id, true
		} else {
			gid, hasGID = id, true
		}
	}
	if !hasUID || !hasGID {
		return 0, 0, errors.New("missing credentials")
	}
	if mixed {
		return uid, gid, errMixedCredentials
	}
	return uid, gid, nil
}

// parseIDs reads the real, effective, saved and filesystem IDs, in this order.
func parseIDs(fields []string) (effective uint32, same bool, err error) {
	if len(fields) != 4 {
		return 0, false, errors.New("invalid credentials")
	}
	var ids [4]uint32
	for i, field := range fields {
		id, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return 0, false, err
		}
		ids[i] = uint32(id)
	}
	effective = ids[1]
	return effective, ids == [4]uint32{effective, effective, effective, effective}, nil
}
