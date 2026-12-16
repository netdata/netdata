// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import "strings"

// adapterInfo is one adapter in the output of megacli-disk-info (-LDPDInfo).
type adapterInfo struct {
	state  string
	drives map[string]*driveInfo // by PD number
}

type driveInfo struct {
	adapterNumber      string
	wwn                string
	slotNumber         string
	position           string
	driveType          string
	mediaErrors        string
	predictiveFailures string
}

// parseAdapters returns the adapters by number.
func parseAdapters(output []byte) map[string]*adapterInfo {
	adapters := make(map[string]*adapterInfo)
	var adapterNumber string
	var adapter *adapterInfo
	var drive *driveInfo

	for line := range strings.Lines(string(output)) {
		line = strings.TrimSpace(line)
		if number, ok := strings.CutPrefix(line, "Adapter #"); ok {
			adapterNumber = number
			adapter = &adapterInfo{
				drives: make(map[string]*driveInfo),
			}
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
			adapter.state = value
		case "PD": // PD: 0 Information
			pdNumber, _, _ := strings.Cut(value, " ")
			drive = &driveInfo{
				adapterNumber: adapterNumber,
			}
			adapter.drives[pdNumber] = drive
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
	case "WWN":
		d.wwn = value
	case "Slot Number":
		d.slotNumber = value
	case "Drive's position":
		d.position = value
	case "PD Type":
		d.driveType = value
	case "Media Error Count":
		d.mediaErrors = value
	case "Predictive Failure Count":
		d.predictiveFailures = value
	}
}
