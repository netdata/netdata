// SPDX-License-Identifier: GPL-3.0-or-later

package procfs

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
)

// maxStatus leaves room for several thousand supplementary groups. An account
// with subordinate group IDs can give its process a list of up to 700 KB.
const maxStatus = 64 << 10

// Status is the part of a procfs status file that decides who a process is.
type Status struct {
	// UID and GID are the effective IDs.
	UID uint32
	GID uint32
	// Mixed is set when the real, effective, saved and filesystem IDs differ.
	Mixed bool
	// PIDNamespaces counts the PID namespaces between the reader and the process.
	PIDNamespaces int
}

// ReadStatus takes the procfs directory of the process.
func ReadStatus(dir string) (Status, error) {
	data, err := ReadBounded(filepath.Join(dir, "status"), maxStatus)
	if err != nil {
		return Status{}, err
	}
	return parseStatus(string(data))
}

func parseStatus(text string) (Status, error) {
	var s Status
	var hasUID, hasGID bool
	for line := range strings.SplitSeq(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		var err error
		switch f[0] {
		case "Uid:":
			s.UID, err = s.parseIDs(f[1:])
			hasUID = true
		case "Gid:":
			s.GID, err = s.parseIDs(f[1:])
			hasGID = true
		case "NSpid:":
			s.PIDNamespaces = len(f) - 1
		}
		if err != nil {
			return Status{}, err
		}
	}
	if !hasUID || !hasGID {
		return Status{}, errors.New("missing credentials")
	}
	return s, nil
}

// parseIDs reads the real, effective, saved and filesystem IDs, in this order.
func (s *Status) parseIDs(fields []string) (effective uint32, err error) {
	if len(fields) != 4 {
		return 0, errors.New("invalid credentials")
	}
	var ids [4]uint32
	for i, field := range fields {
		id, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return 0, err
		}
		ids[i] = uint32(id)
	}
	effective = ids[1]
	s.Mixed = s.Mixed || ids != [4]uint32{effective, effective, effective, effective}
	return effective, nil
}
