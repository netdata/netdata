// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"math"
	"strconv"
)

// https://networkupstools.org/docs/developer-guide.chunked/apas02.html
const (
	varBatteryCharge         = "battery.charge"
	varBatteryRuntime        = "battery.runtime"
	varBatteryVoltage        = "battery.voltage"
	varBatteryVoltageNominal = "battery.voltage.nominal"
	varBatteryType           = "battery.type"

	varInputVoltage          = "input.voltage"
	varInputVoltageNominal   = "input.voltage.nominal"
	varInputCurrent          = "input.current"
	varInputCurrentNominal   = "input.current.nominal"
	varInputFrequency        = "input.frequency"
	varInputFrequencyNominal = "input.frequency.nominal"

	varOutputVoltage          = "output.voltage"
	varOutputVoltageNominal   = "output.voltage.nominal"
	varOutputCurrent          = "output.current"
	varOutputCurrentNominal   = "output.current.nominal"
	varOutputFrequency        = "output.frequency"
	varOutputFrequencyNominal = "output.frequency.nominal"

	varUpsLoad             = "ups.load"
	varUpsRealPower        = "ups.realpower"
	varUpsRealPowerNominal = "ups.realpower.nominal"
	varUpsTemperature      = "ups.temperature"
	varUpsStatus           = "ups.status"

	varDeviceModel  = "device.model"
	varDeviceSerial = "device.serial"
	varDeviceMfr    = "device.mfr"
	varDeviceType   = "device.type"
)

func (ups upsUnit) has(variable string) bool {
	_, ok := ups.vars[variable]
	return ok
}

// reading returns a variable in hundredths, or NaN when it is missing or not a usable number.
func (ups upsUnit) reading(variable string) float64 {
	return hundredths(parseNumber(ups.vars[variable]))
}

func (ups upsUnit) hasOutputPower() bool {
	return ups.has(varUpsRealPower) || ups.has(varUpsLoad)
}

// outputPower returns the output power in hundredths of a watt: the measured ups.realpower, or the load percentage
// of ups.realpower.nominal for a UPS that does not measure it.
func (ups upsUnit) outputPower() float64 {
	if ups.has(varUpsRealPower) {
		return ups.reading(varUpsRealPower)
	}
	load := parseNumber(ups.vars[varUpsLoad])
	rated := parseNumber(ups.vars[varUpsRealPowerNominal])
	if rated == 0 {
		return math.NaN()
	}
	return hundredths(load / 100 * rated)
}

// anyReading reports whether at least one UPS reports a usable reading or status. Rated power has no chart of its
// own but still shows that the UPS is readable.
func anyReading(units []upsUnit) bool {
	for _, ups := range units {
		if ups.has(varUpsStatus) || !math.IsNaN(ups.reading(varUpsRealPowerNominal)) || !math.IsNaN(ups.outputPower()) {
			return true
		}
		for _, variable := range readingVariables {
			if !math.IsNaN(ups.reading(variable.name)) {
				return true
			}
		}
	}
	return false
}

// hundredths converts v to the integer hundredths that charts.yaml divides by 100. The charts send signed 64-bit
// integers, so values outside that range are gaps.
func hundredths(v float64) float64 {
	raw := math.Trunc(v * 100)
	if raw < math.MinInt64 || raw >= -float64(math.MinInt64) {
		return math.NaN()
	}
	return raw
}

func parseNumber(s string) float64 {
	if s == "" {
		return math.NaN()
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}
