// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// driveID identifies a drive as one controller reports it. Several controllers can report the same drive.
type driveID struct {
	controllerNumber int
	wwn              string
}

// driveInfo is one physical drive in the output of storcli-drives-info (/cALL/eALL/sALL show all).
type driveInfo struct {
	summary    driveSummary
	state      driveState
	attributes driveAttributes
}

type driveSummary struct {
	EnclosureSlot string `json:"EID:Slt"` // for example "252:3"
	MediaType     string `json:"Med"`
}

type driveState struct {
	MediaErrors        textValue `json:"Media Error Count"`
	OtherErrors        textValue `json:"Other Error Count"`
	PredictiveFailures textValue `json:"Predictive Failure Count"`
	Temperature        string    `json:"Drive Temperature"`
	SMARTAlert         string    `json:"S.M.A.R.T alert flagged by drive"`
}

type driveAttributes struct {
	WWN string `json:"WWN"`
}

// jsonSections are the objects of a StorCLI reply, whose names contain the drive path, such as
// "Drive /c0/e252/s0 State".
type jsonSections map[string]json.RawMessage

// parseDrives returns the drives that have a WWN.
func parseDrives(replies []controllerReply[jsonSections]) (map[driveID]*driveInfo, error) {
	drives := make(map[driveID]*driveInfo)
	for _, reply := range replies {
		for _, section := range slices.Sorted(maps.Keys(reply.ResponseData)) {
			driveName, ok := strings.CutSuffix(section, " - Detailed Information")
			if !ok || !strings.HasPrefix(driveName, "Drive /") {
				continue
			}
			drive, err := parseDrive(reply.ResponseData, driveName)
			if err != nil {
				return nil, err
			}
			id := driveID{
				controllerNumber: reply.CommandStatus.ControllerNumber,
				wwn:              drive.attributes.WWN,
			}
			if _, ok := drives[id]; !ok && id.wwn != "" {
				drives[id] = drive
			}
		}
	}
	return drives, nil
}

// parseDrive reads the sections of the drive with a name such as "Drive /c0/e252/s0".
func parseDrive(sections jsonSections, driveName string) (*driveInfo, error) {
	summaries, err := decodeSection[[]driveSummary](sections, driveName)
	if err != nil {
		return nil, err
	}
	if len(summaries) == 0 {
		return nil, fmt.Errorf("StorCLI output section %q is empty", driveName)
	}
	details, err := decodeSection[jsonSections](sections, driveName+" - Detailed Information")
	if err != nil {
		return nil, err
	}
	state, err := decodeSection[driveState](details, driveName+" State")
	if err != nil {
		return nil, err
	}
	attributes, err := decodeSection[driveAttributes](details, driveName+" Device attributes")
	if err != nil {
		return nil, err
	}
	return &driveInfo{
		summary:    summaries[0],
		state:      state,
		attributes: attributes,
	}, nil
}

func decodeSection[T any](sections jsonSections, name string) (T, error) {
	var section T
	data, ok := sections[name]
	if !ok {
		return section, fmt.Errorf("StorCLI output has no section %q", name)
	}
	if err := json.Unmarshal(data, &section); err != nil {
		return section, fmt.Errorf("decode the StorCLI output section %q: %w", name, err)
	}
	return section, nil
}

// location returns the enclosure and slot numbers, or empty strings if StorCLI did not report both.
func (d *driveInfo) location() (enclosure, slot string) {
	enclosure, slot, ok := strings.Cut(d.summary.EnclosureSlot, ":")
	if !ok || strings.Contains(slot, ":") {
		return "", ""
	}
	return enclosure, slot
}
