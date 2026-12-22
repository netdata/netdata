// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import "strings"

// adapterInfo is one adapter in the output of megacli-disk-info (-LDPDInfo).
type adapterInfo struct {
	state  virtualDriveState // the worst state among its virtual drives
	drives []*driveInfo      // a drive repeats for each virtual drive it belongs to
}

// virtualDriveState goes from best to worst, so the greatest one is the state of an adapter with
// several virtual drives. The zero value is no state.
type virtualDriveState int

const (
	stateOptimal virtualDriveState = iota + 1
	stateUnknown                   // worse than optimal, but never hides a known problem
	statePartiallyDegraded
	stateDegraded
	stateFailed
)

func parseVirtualDriveState(value string) virtualDriveState {
	switch strings.ToLower(value) {
	case "optimal":
		return stateOptimal
	case "partially degraded":
		return statePartiallyDegraded
	case "degraded":
		return stateDegraded
	case "failed", "offline":
		return stateFailed
	default:
		return stateUnknown
	}
}

type driveInfo struct {
	adapterNumber      string
	enclosureNumber    string // "N/A" without an enclosure
	slotNumber         string
	wwn                string // empty in the output of old MegaCLI versions
	position           string
	driveType          string
	mediaErrors        string
	predictiveFailures string
}

// parseAdapters returns the adapters by number. MegaCLI prints one state for each virtual drive, and
// restarts the PD numbers for every span and virtual drive.
func parseAdapters(output []byte) map[string]*adapterInfo {
	adapters := make(map[string]*adapterInfo)
	var adapterNumber string
	var adapter *adapterInfo
	var drive *driveInfo

	for line := range strings.Lines(string(output)) {
		line = strings.TrimSpace(line)
		if number, ok := strings.CutPrefix(line, "Adapter #"); ok {
			adapterNumber = number
			adapter = &adapterInfo{}
			adapters[adapterNumber] = adapter
			drive = nil
			continue
		}
		if adapter == nil {
			continue
		}

		name, value := cutField(line)
		switch name {
		case "State":
			adapter.state = max(adapter.state, parseVirtualDriveState(value))
		case "PD": // PD: 0 Information
			drive = &driveInfo{
				adapterNumber: adapterNumber,
			}
			adapter.drives = append(adapter.drives, drive)
		default:
			if drive != nil {
				drive.setField(name, value)
			}
		}
	}
	return adapters
}

func (d *driveInfo) setField(name, value string) {
	switch name {
	case "Enclosure Device ID":
		d.enclosureNumber = value
	case "Slot Number":
		d.slotNumber = value
	case "WWN":
		d.wwn = value
	case "Drive's position", "Drive's postion": // old MegaCLI versions have the typo
		d.position = value
	case "PD Type":
		d.driveType = value
	case "Media Error Count":
		d.mediaErrors = value
	case "Predictive Failure Count":
		d.predictiveFailures = value
	}
}

// driveID tells drives apart: by WWN, or by place if MegaCLI does not report the WWN.
type driveID struct {
	wwn string

	adapterNumber   string
	enclosureNumber string
	slotNumber      string
}

// id returns false for a drive with neither a WWN nor a slot.
func (d *driveInfo) id() (driveID, bool) {
	if d.wwn != "" {
		return driveID{
			wwn: d.wwn,
		}, true
	}
	return driveID{
		adapterNumber:   d.adapterNumber,
		enclosureNumber: d.enclosureNumber,
		slotNumber:      d.slotNumber,
	}, d.slotNumber != ""
}
