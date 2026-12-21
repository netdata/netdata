// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	rxPowerDBM = iota
	txPowerDBM
	laserBiasMA
	temperatureC
	voltageV
)

var ddmFieldNames = [...]string{
	rxPowerDBM:   "rx_power",
	txPowerDBM:   "tx_power",
	laserBiasMA:  "bias_current",
	temperatureC: "temperature",
	voltageV:     "voltage",
}

// A nil reading means the report did not include that field.
type moduleDDM [len(ddmFieldNames)]*float64

func parseEEPROM(bs []byte) (moduleDDM, error) {
	var ddm moduleDDM
	for line := range strings.Lines(string(bs)) {
		metric, value, ok := cutTrimSpace(line, ":")
		if !ok {
			continue
		}

		var err error
		switch metric {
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
			return moduleDDM{}, fmt.Errorf("parse %s: %w", metric, err)
		}
	}
	if ddm == (moduleDDM{}) {
		return moduleDDM{}, errors.New("module has no DDM readings")
	}
	return ddm, nil
}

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

// Validate both reported units even though each chart uses only one of them.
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
	b, a, ok := strings.Cut(s, sep)
	return strings.TrimSpace(b), strings.TrimSpace(a), ok
}
