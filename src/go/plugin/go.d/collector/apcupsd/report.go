// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// statusReport holds the values of an apcupsd status report that the charts use. Fields are named after the report
// keys; a nil number was not reported. Example reports: https://github.com/therealbstern/apcupsd/tree/master/examples/status
type statusReport struct {
	status   string   // STATUS: space-separated flags; the daemon sends COMMLOST and SHUTTING DOWN alone
	selftest string   // SELFTEST: result code of the last self-test, ?? written as UNK
	battdate string   // BATTDATE: date of the last battery replacement (MM/DD/YY or YYYY-MM-DD)
	bcharge  *float64 // BCHARGE: battery charge (percent)
	battv    *float64 // BATTV: battery voltage (volts)
	nombattv *float64 // NOMBATTV: nominal battery voltage (volts)
	linev    *float64 // LINEV: input line voltage (volts)
	minlinev *float64 // MINLINEV: minimum input line voltage (volts)
	maxlinev *float64 // MAXLINEV: maximum input line voltage (volts)
	linefreq *float64 // LINEFREQ: input line frequency (Hz)
	outputv  *float64 // OUTPUTV: output voltage (volts)
	loadpct  *float64 // LOADPCT: load (percent of capacity)
	itemp    *float64 // ITEMP: internal temperature (Celsius)
	nompower *float64 // NOMPOWER: nominal output power (watts)
	timeleft *float64 // TIMELEFT: estimated runtime on battery (minutes)
}

// parseStatusReport reads "KEY : value" lines. N/A values are not reported. A number that does not parse fails the
// report.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/lib/apcstatus.c#L30
func parseStatusReport(resp []byte) (*statusReport, error) {
	var report statusReport

	for line := range bytes.Lines(resp) {
		key, value, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if value == "N/A" {
			continue
		}

		var err error

		switch key {
		case "STATUS":
			if value == "SHUTTING DOWN" {
				value = "SHUTTING_DOWN"
			}
			report.status = value
		case "SELFTEST":
			if value == "??" {
				value = "UNK"
			}
			report.selftest = value
		case "BATTDATE":
			report.battdate = value
		case "BCHARGE":
			report.bcharge, err = parseNumber(value)
		case "BATTV":
			report.battv, err = parseNumber(value)
		case "NOMBATTV":
			report.nombattv, err = parseNumber(value)
		case "LINEV":
			report.linev, err = parseNumber(value)
		case "MINLINEV":
			report.minlinev, err = parseNumber(value)
		case "MAXLINEV":
			report.maxlinev, err = parseNumber(value)
		case "LINEFREQ":
			report.linefreq, err = parseNumber(value)
		case "OUTPUTV":
			report.outputv, err = parseNumber(value)
		case "NOMOUTV":
			// Not charted, but an invalid value fails the report like any other number.
			_, err = parseNumber(value)
		case "LOADPCT":
			report.loadpct, err = parseNumber(value)
		case "ITEMP":
			report.itemp, err = parseNumber(value)
		case "NOMPOWER":
			report.nompower, err = parseNumber(value)
		case "TIMELEFT":
			report.timeleft, err = parseNumber(value)
		}
		if err != nil {
			return nil, fmt.Errorf("line '%s': %w", strings.TrimSpace(string(line)), err)
		}
	}

	return &report, nil
}

// parseNumber reads the number before the unit, as in "230.0 Volts".
func parseNumber(value string) (*float64, error) {
	number, _, _ := strings.Cut(value, " ")
	f, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return nil, err
	}
	return &f, nil
}
