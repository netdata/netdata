// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
)

func parseSsacliControllersInfo(data []byte) (map[string]*hpssaController, error) {
	var (
		cntrl *hpssaController
		arr   *hpssaArray
		ld    *hpssaLogicalDrive
		pd    *hpssaPhysicalDrive

		line       string
		prevLine   string
		section    string
		unassigned bool
	)

	controllers := make(map[string]*hpssaController)

	sc := bufio.NewScanner(bytes.NewReader(data))

	for sc.Scan() {
		prevLine = line
		line = sc.Text()

		switch {
		case line == "":
			section = ""
			continue
		case strings.HasPrefix(line, "HPE Smart Array"), strings.HasPrefix(line, "Smart Array"):
			section = "controller"

			v, err := parseControllerLine(line)
			if err != nil {
				return nil, err
			}

			cntrl = v
			controllers[cntrl.slot] = cntrl

			continue
		case strings.HasPrefix(line, "   Array:") && cntrl != nil:
			section = "array"
			unassigned = false

			arr = parseArrayLine(line)
			cntrl.arrays[arr.id] = arr

			continue
		case strings.HasPrefix(line, "      Logical Drive:") && cntrl != nil && arr != nil:
			section = "logical drive"

			ld = parseLogicalDriveLine(line)
			arr.logicalDrives[arr.id] = ld

			continue
		case strings.HasPrefix(line, "      physicaldrive") && prevLine == "":
			section = "physical drive"

			if unassigned && cntrl == nil {
				return nil, fmt.Errorf("unassigned drive but controller is nil (line '%s')", line)
			}
			if !unassigned && ld == nil {
				return nil, fmt.Errorf("assigned drive but logical device is nil (line '%s')", line)
			}

			v, err := parsePhysicalDriveLine(line)
			if err != nil {
				return nil, err
			}

			pd = v
			if unassigned {
				cntrl.unassignedDrives[pd.location] = pd
			} else {
				ld.physicalDrives[pd.location] = pd
			}

			continue
		case strings.HasPrefix(line, "   Unassigned"):
			unassigned = true
			continue
		}

		switch section {
		case "controller":
			parseControllerSectionLine(line, cntrl)
		case "array":
			parseArraySectionLine(line, arr)
		case "logical drive":
			parseLogicalDriveSectionLine(line, ld)
		case "physical drive":
			parsePhysicalDriveSectionLine(line, pd)
		}
	}

	// A partial inventory would retire every device after the unreadable line.
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan controller report: %w", err)
	}
	if len(controllers) == 0 {
		return nil, fmt.Errorf("no controllers found")
	}

	return controllers, nil
}

func parseControllerLine(line string) (*hpssaController, error) {
	parts := strings.Fields(strings.TrimPrefix(line, "Smart Array "))
	if len(parts) < 4 {
		return nil, fmt.Errorf("malformed Smart Array line: '%s'", line)
	}

	cntrl := &hpssaController{
		model:            parts[0],
		slot:             parts[3],
		arrays:           make(map[string]*hpssaArray),
		unassignedDrives: make(map[string]*hpssaPhysicalDrive),
	}

	return cntrl, nil
}

func parseArrayLine(line string) *hpssaArray {
	arr := &hpssaArray{
		id:            getColonSepValue(line),
		logicalDrives: make(map[string]*hpssaLogicalDrive),
	}

	return arr
}

func parseLogicalDriveLine(line string) *hpssaLogicalDrive {
	ld := &hpssaLogicalDrive{
		id:             getColonSepValue(line),
		physicalDrives: make(map[string]*hpssaPhysicalDrive),
	}

	return ld
}

func parsePhysicalDriveLine(line string) (*hpssaPhysicalDrive, error) {
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed physicaldrive line: '%s'", line)
	}

	pd := &hpssaPhysicalDrive{
		location: parts[1],
	}

	return pd, nil
}

func parseControllerSectionLine(line string, cntrl *hpssaController) {
	const indent = "   "

	switch {
	case strings.HasPrefix(line, indent+"Controller Status:"):
		cntrl.controllerStatus = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Cache Board Present:"):
		cntrl.cacheBoardPresent = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Cache Status:"):
		cntrl.cacheStatus = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Controller Temperature (C):"):
		cntrl.controllerTemperatureC = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Cache Module Temperature (C):"):
		cntrl.cacheModuleTemperatureC = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Battery/Capacitor Status:"):
		cntrl.batteryCapacitorStatus = getColonSepValue(line)
	}
}

func parseArraySectionLine(line string, arr *hpssaArray) {
	const indent = "      "

	switch {
	case strings.HasPrefix(line, indent+"Interface Type:"):
		arr.interfaceType = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Status:"):
		arr.status = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Array Type:"):
		arr.arrayType = getColonSepValue(line)
	}
}

func parseLogicalDriveSectionLine(line string, ld *hpssaLogicalDrive) {
	const indent = "         "

	switch {
	case strings.HasPrefix(line, indent+"Status:"):
		ld.status = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Disk Name:"):
		ld.diskName = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Drive Type:"):
		ld.driveType = getColonSepValue(line)
	}
}

func parsePhysicalDriveSectionLine(line string, pd *hpssaPhysicalDrive) {
	const indent = "         "

	switch {
	case strings.HasPrefix(line, indent+"Status:"):
		pd.status = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Drive Type:"):
		pd.driveType = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Interface Type:"):
		pd.interfaceType = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Model:"):
		pd.model = getColonSepValue(line)
	case strings.HasPrefix(line, indent+"Current Temperature (C):"):
		pd.currentTemperatureC = getColonSepValue(line)
	}
}

func getColonSepValue(line string) string {
	_, after, ok := strings.Cut(line, ":")
	if !ok {
		return ""
	}
	return strings.TrimSpace(after)
}
