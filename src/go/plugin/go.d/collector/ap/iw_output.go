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
)

// accessPoint is a local wireless interface of type AP and the totals of its connected stations.
type accessPoint struct {
	device   string // interface name
	ssid     string
	stations stationTotals
}

// stationTotals sums the readings of the stations connected to one access point. A nil field means that no station
// reported the reading.
type stationTotals struct {
	clients   *int64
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

// hasReadings reports whether the totals hold a value that is charted on its own.
func (s stationTotals) hasReadings() bool {
	// Signal and bitrate are averages and require a station count.
	return s.clients != nil || s.rxBytes != nil || s.txBytes != nil ||
		s.rxPackets != nil || s.txPackets != nil || s.txRetries != nil || s.txFailed != nil
}

// parseIwDev returns the interfaces of type AP that `iw dev` lists, in the order listed.
func parseIwDev(output []byte) ([]accessPoint, error) {
	type iwInterface struct {
		name, ssid, typ string
	}
	var ifaces []*iwInterface
	seen := make(map[string]bool)
	var iface *iwInterface

	sc := bufio.NewScanner(bytes.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())

		switch {
		case strings.HasPrefix(line, "Interface"):
			parts := strings.Fields(line)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid interface line: '%s'", line)
			}
			name := parts[1]
			if !seen[name] {
				iface = &iwInterface{
					name: name,
				}
				seen[name] = true
				ifaces = append(ifaces, iface)
			}
		case strings.HasPrefix(line, "ssid") && iface != nil:
			ssid := strings.TrimSpace(strings.TrimPrefix(line, "ssid"))
			if ssid == "" {
				return nil, fmt.Errorf("invalid ssid line: '%s'", line)
			}
			iface.ssid = ssid
		case strings.HasPrefix(line, "type") && iface != nil:
			parts := strings.Fields(line)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid type line: '%s'", line)
			}
			iface.typ = parts[1]
		}
	}

	var aps []accessPoint
	for _, iface := range ifaces {
		if strings.EqualFold(iface.typ, "AP") {
			aps = append(aps, accessPoint{
				device: iface.name,
				ssid:   iface.ssid,
			})
		}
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
			addTo(&s.clients, 1)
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
