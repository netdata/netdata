// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

// poolState is the health of a thin pool. A pool has one state at a time.
type poolState string

const (
	stateHealthy          poolState = "healthy"
	stateInactive         poolState = "inactive"
	stateOutOfData        poolState = "out_of_data"        // full: writes to new space wait or fail
	stateMetadataReadOnly poolState = "metadata_read_only" // writes to new space fail
	statePartial          poolState = "partial"            // LVM cannot find a physical volume of the pool
	stateFailed           poolState = "failed"             // the kernel permits no I/O
	stateUnreadable       poolState = "unreadable"         // active, but lvs does not report it
	stateUnknown          poolState = "unknown"
)

var poolStates = []string{
	string(stateHealthy),
	string(stateInactive),
	string(stateOutOfData),
	string(stateMetadataReadOnly),
	string(statePartial),
	string(stateFailed),
	string(stateUnreadable),
	string(stateUnknown),
}

// The characters of lv_attr that show the state of a volume, see lvs(8).
const (
	attrState  = 4 // a: active, c: active and the metadata needs a check, -: inactive or not known
	attrHealth = 8 // F: failed, M: metadata read-only, D: out of data space, p: partial, -: no problem
)

func (lv logicalVolume) isActive() bool {
	return len(lv.Attr) > attrState && (lv.Attr[attrState] == 'a' || lv.Attr[attrState] == 'c')
}

func (lv logicalVolume) hasFailed() bool {
	return len(lv.Attr) > attrHealth && lv.Attr[attrHealth] == 'F'
}

// isRunning reports whether the row of a pool shows that the kernel runs the pool.
func (lv logicalVolume) isRunning() bool {
	return lv.isActive() || lv.DataPercent != "" || lv.hasFailed()
}

// poolState returns the state of a thin pool. For a pool with a missing physical volume, lvs prints only p, whatever
// its other problems are. Such a pool has failed if it is running and has no usage, and is read-only if its metadata
// needs a check.
func (lv logicalVolume) poolState(running bool) poolState {
	if len(lv.Attr) <= attrHealth {
		return stateUnknown
	}
	health, hasUsage := lv.Attr[attrHealth], lv.DataPercent != ""

	switch {
	case lv.hasFailed(), health == 'p' && running && !hasUsage:
		return stateFailed
	case health == 'M', lv.Attr[attrState] == 'c':
		return stateMetadataReadOnly
	case health == 'D':
		return stateOutOfData
	case health == 'p':
		return statePartial
	case health == '-' && hasUsage:
		return stateHealthy
	case health == '-' && !running:
		return stateInactive
	default:
		return stateUnknown
	}
}
