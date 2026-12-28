// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strings"
)

// parseReport returns the controllers in the output of "ssacli ctrl all show config detail" by slot, at least one.
func parseReport(output []byte) (map[string]*controller, error) {
	p := reportParser{
		controllers: make(map[string]*controller),
	}
	sc := bufio.NewScanner(bytes.NewReader(output))
	var prevLine string
	for sc.Scan() {
		line := sc.Text()
		if err := p.parseLine(line, prevLine); err != nil {
			return nil, err
		}
		prevLine = line
	}
	// A partial report would retire every device after the unreadable line.
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(p.controllers) == 0 {
		return nil, errors.New("no controllers found")
	}
	return p.controllers, nil
}

// reportParser reads a report line by line. The report nests by indentation: controllers have arrays and unassigned
// drives, arrays have logical drives, followed by the physical drives.
type reportParser struct {
	controllers map[string]*controller

	// The devices that the current line belongs to.
	controller   *controller
	array        *array
	logicalDrive *logicalDrive
	unassigned   bool // the physical drives belong to no array

	// The device whose fields the parser reads, up to the next blank line. No device if setField is nil.
	fieldIndent string
	setField    func(name, value string)
}

func (p *reportParser) parseLine(line, prevLine string) error {
	switch {
	case line == "":
		p.setField = nil
	case strings.HasPrefix(line, "HPE Smart Array"), strings.HasPrefix(line, "Smart Array"):
		return p.startController(line)
	case strings.HasPrefix(line, "   Array:") && p.controller != nil:
		p.startArray(line)
	case strings.HasPrefix(line, "      Logical Drive:") && p.array != nil:
		p.startLogicalDrive(line)
	case strings.HasPrefix(line, "      physicaldrive") && prevLine == "":
		// Enclosures list their drives in such lines too, but not after a blank line.
		return p.startPhysicalDrive(line)
	case strings.HasPrefix(line, "   Unassigned"):
		p.unassigned = true
	default:
		p.parseField(line)
	}
	return nil
}

func (p *reportParser) startController(line string) error {
	// For example, "HPE Smart Array P408i-a SR Gen10 in Slot 0 (Embedded)".
	name, location, _ := strings.Cut(line, " in Slot ")
	_, model, _ := strings.Cut(name, "Smart Array")
	model = strings.TrimSpace(model)
	slot, _, _ := strings.Cut(location, " ")
	if model == "" || slot == "" {
		return fmt.Errorf("malformed controller line %q", line)
	}
	ctrl := &controller{
		model:            model,
		slot:             slot,
		arrays:           make(map[string]*array),
		unassignedDrives: make(map[string]*physicalDrive),
	}
	p.controllers[ctrl.slot] = ctrl
	p.controller = ctrl
	p.fieldIndent, p.setField = "   ", ctrl.setField
	return nil
}

func (p *reportParser) startArray(line string) {
	arr := &array{
		id:            valueAfterColon(line),
		logicalDrives: make(map[string]*logicalDrive),
	}
	p.controller.arrays[arr.id] = arr
	p.array = arr
	p.unassigned = false
	p.fieldIndent, p.setField = "      ", arr.setField
}

func (p *reportParser) startLogicalDrive(line string) {
	ld := &logicalDrive{
		id:             valueAfterColon(line),
		physicalDrives: make(map[string]*physicalDrive),
	}
	p.array.logicalDrives[ld.id] = ld
	p.logicalDrive = ld
	p.fieldIndent, p.setField = "         ", ld.setField
}

func (p *reportParser) startPhysicalDrive(line string) error {
	parts := strings.Fields(line)
	if len(parts) != 2 {
		return fmt.Errorf("malformed physical drive line %q", line)
	}
	pd := &physicalDrive{
		location: parts[1],
	}
	switch {
	case p.unassigned && p.controller != nil:
		p.controller.unassignedDrives[pd.location] = pd
	case p.unassigned:
		return fmt.Errorf("unassigned physical drive %s has no controller", pd.location)
	case p.logicalDrive != nil:
		p.logicalDrive.physicalDrives[pd.location] = pd
	default:
		return fmt.Errorf("physical drive %s has no logical drive", pd.location)
	}
	p.fieldIndent, p.setField = "         ", pd.setField
	return nil
}

func (p *reportParser) parseField(line string) {
	if p.setField == nil {
		return
	}
	// The name of a more deeply nested field keeps the rest of its indentation, so it matches no field of the device.
	field, ok := strings.CutPrefix(line, p.fieldIndent)
	if !ok {
		return
	}
	if name, value, ok := strings.Cut(field, ":"); ok {
		p.setField(name, strings.TrimSpace(value))
	}
}

func (c *controller) setField(name, value string) {
	switch name {
	case "Controller Status":
		c.status = value
	case "Controller Temperature (C)":
		c.temperature = value
	case "Cache Board Present":
		c.cacheBoardPresent = value
	case "Cache Status":
		c.cacheStatus = value
	case "Cache Module Temperature (C)":
		c.cacheTemperature = value
	case "Battery/Capacitor Status":
		c.batteryStatus = value
	}
}

func (a *array) setField(name, value string) {
	switch name {
	case "Status":
		a.status = value
	case "Interface Type":
		a.interfaceType = value
	case "Array Type":
		a.arrayType = value
	}
}

func (d *logicalDrive) setField(name, value string) {
	switch name {
	case "Status":
		d.status = value
	case "Disk Name":
		d.diskName = value
	case "Drive Type":
		d.driveType = value
	}
}

func (d *physicalDrive) setField(name, value string) {
	switch name {
	case "Status":
		d.status = value
	case "Current Temperature (C)":
		d.temperature = value
	case "Interface Type":
		d.interfaceType = value
	case "Drive Type":
		d.driveType = value
	case "Model":
		d.model = value
	}
}

func valueAfterColon(line string) string {
	_, value, _ := strings.Cut(line, ":")
	return strings.TrimSpace(value)
}
