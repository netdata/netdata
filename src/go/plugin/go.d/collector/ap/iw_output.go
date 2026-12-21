// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"bufio"
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// accessPoint is a local wireless interface of type AP and the totals of its connected stations.
type accessPoint struct {
	device   string // interface name
	ssid     string
	stations stationTotals
}

// stationTotals sums the readings of the stations connected to one access point. A nil reading means that no station
// reported it.
type stationTotals struct {
	clients   int64
	rxBytes   *int64
	rxPackets *int64
	txBytes   *int64
	txPackets *int64
	txRetries *int64
	txFailed  *int64
	signalAvg *int64
	txBitrate *float64
	rxBitrate *float64
}

// parseIwDev returns the interfaces of type AP that `iw dev` lists, in the order listed. `iw dev` prints a block per
// wireless device: a header, `Interface <name>` or `Unnamed/non-netdev interface` for a device without a network
// interface, followed by attribute lines such as `ssid <ssid>` and `type <type>`. Type names can have several words,
// such as `mesh point`.
func parseIwDev(output []byte) ([]accessPoint, error) {
	type device struct {
		name, ssid, typ string
	}
	var devices []device

	sc := bufio.NewScanner(bytes.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, value, _ := strings.Cut(line, " ")

		switch {
		case key == "Interface":
			if value == "" || strings.ContainsFunc(value, unicode.IsSpace) {
				return nil, fmt.Errorf("invalid interface line: '%s'", line)
			}
			devices = append(devices, device{
				name: value,
			})
		case line == "Unnamed/non-netdev interface":
			devices = append(devices, device{})
		case len(devices) == 0:
			// A line before the first device, such as `phy#0`.
		case key == "ssid":
			devices[len(devices)-1].ssid = value
		case key == "type":
			devices[len(devices)-1].typ = value
		}
	}

	var aps []accessPoint
	seen := make(map[string]bool)
	for _, dev := range devices {
		if dev.name == "" || seen[dev.name] || !strings.EqualFold(dev.typ, "AP") {
			continue
		}
		seen[dev.name] = true
		aps = append(aps, accessPoint{
			device: dev.name,
			ssid:   dev.ssid,
		})
	}
	return aps, nil
}

// parseStationDump sums the readings of the stations that `iw <iface> station dump` lists.
func parseStationDump(output []byte) stationTotals {
	var s stationTotals

	sc := bufio.NewScanner(bytes.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())

		if strings.HasPrefix(line, "Station") {
			s.clients++
			continue
		}

		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v, ok := parseStationValue(value)
		if !ok {
			continue
		}

		switch field {
		case "rx bytes":
			addTo(&s.rxBytes, int64(v))
		case "rx packets":
			addTo(&s.rxPackets, int64(v))
		case "tx bytes":
			addTo(&s.txBytes, int64(v))
		case "tx packets":
			addTo(&s.txPackets, int64(v))
		case "tx retries":
			addTo(&s.txRetries, int64(v))
		case "tx failed":
			addTo(&s.txFailed, int64(v))
		case "signal avg":
			addTo(&s.signalAvg, int64(v))
		case "tx bitrate":
			addTo(&s.txBitrate, v)
		case "rx bitrate":
			addTo(&s.rxBitrate, v)
		}
	}

	return s
}

// parseStationValue returns the number a station field value starts with, such as -38 in `-38 [-39, -39] dBm`.
// A dash counts as zero; text such as `(unknown)` and non-finite numbers are not readings.
func parseStationValue(value string) (float64, bool) {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return 0, false
	}
	if fields[0] == "-" {
		return 0, true
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func addTo[T int64 | float64](total **T, v T) {
	if *total == nil {
		*total = new(T)
	}
	**total += v
}
