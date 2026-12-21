// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Indices of the readings in moduleDDM.
const (
	rxPowerDBM = iota
	txPowerDBM
	laserBiasMA
	temperatureC
	voltageV
)

// ddmFieldNames are the MeasureSet field names of the readings, by index.
var ddmFieldNames = [...]string{
	rxPowerDBM:   "rx_power",
	txPowerDBM:   "tx_power",
	laserBiasMA:  "bias_current",
	temperatureC: "temperature",
	voltageV:     "voltage",
}

// moduleDDM holds the DDM readings of one module report. A nil reading means the report did not include it.
type moduleDDM [len(ddmFieldNames)]*float64

// parseModuleEEPROM reads the DDM readings from `ethtool -m` output. The lines are those of SFP modules (SFF-8472).
// QSFP and CMIS modules report laser bias and power per lane under other names, so only their temperature and
// voltage match. A receive power reported as OMA ("Receiver signal OMA") does not match either.
func parseModuleEEPROM(output []byte) (moduleDDM, error) {
	var ddm moduleDDM
	for line := range strings.Lines(string(output)) {
		name, value, ok := cutTrimSpace(line, ":")
		if !ok {
			continue
		}

		var err error
		switch name {
		case "Laser bias current":
			ddm[laserBiasMA], err = parseDDMValue(value)
		case "Laser output power":
			_, ddm[txPowerDBM], err = parseDDMPair(value)
		case "Receiver signal average optical power":
			_, ddm[rxPowerDBM], err = parseDDMPair(value)
		case "Module temperature":
			ddm[temperatureC], _, err = parseDDMPair(value)
		case "Module voltage":
			ddm[voltageV], err = parseDDMValue(value)
		default:
			continue
		}
		if err != nil {
			return moduleDDM{}, fmt.Errorf("parse %s: %w", name, err)
		}
	}
	if ddm == (moduleDDM{}) {
		return moduleDDM{}, errors.New("module has no DDM readings")
	}
	return ddm, nil
}

// parseDDMValue parses a number followed by its unit, such as "13.088 mA".
func parseDDMValue(s string) (*float64, error) {
	val, _, ok := cutTrimSpace(s, " ")
	if !ok {
		return nil, errors.New("missing value")
	}
	f, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid number: %w", err)
	}
	return &f, nil
}

// parseDDMPair parses a reading given in two units, such as "3.6119 mW / 5.58 dBm". Both values are validated even
// though each chart uses only one of them.
func parseDDMPair(s string) (*float64, *float64, error) {
	first, second, ok := cutTrimSpace(s, "/")
	if !ok {
		return nil, nil, errors.New("missing compound values")
	}
	a, err := parseDDMValue(first)
	if err != nil {
		return nil, nil, err
	}
	b, err := parseDDMValue(second)
	return a, b, err
}

func cutTrimSpace(s, sep string) (string, string, bool) {
	before, after, ok := strings.Cut(s, sep)
	return strings.TrimSpace(before), strings.TrimSpace(after), ok
}
