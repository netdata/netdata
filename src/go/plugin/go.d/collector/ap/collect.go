// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type iwInterface struct {
	name  string
	ssid  string
	typ   string
	stats *stationStats
}

type stationStats struct {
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

func (c *Collector) poll(ctx context.Context) ([]*iwInterface, error) {
	bs, err := c.exec.devices(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing wireless interfaces: %w", err)
	}

	ifaces, err := parseIwDevices(bs)
	if err != nil {
		return nil, fmt.Errorf("parsing AP interfaces: %w", err)
	}
	if len(ifaces) == 0 {
		return nil, errors.New("no type AP interfaces found")
	}

	for _, iface := range ifaces {
		bs, err := c.exec.stationStatistics(ctx, iface.name)
		if err != nil {
			return nil, fmt.Errorf("getting station statistics for %s: %w", iface.name, err)
		}
		iface.stats = parseIwStationStatistics(bs)
	}

	return ifaces, nil
}

func (s *stationStats) hasMetrics() bool {
	// Signal and bitrate are averages and require a station count.
	return s.clients != nil || s.rxBytes != nil || s.txBytes != nil ||
		s.rxPackets != nil || s.txPackets != nil || s.txRetries != nil || s.txFailed != nil
}

func parseIwDevices(resp []byte) ([]*iwInterface, error) {
	ifaces := make(map[string]*iwInterface)
	var iface *iwInterface

	sc := bufio.NewScanner(bytes.NewReader(resp))

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())

		switch {
		case strings.HasPrefix(line, "Interface"):
			parts := strings.Fields(line)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid interface line: '%s'", line)
			}
			name := parts[1]
			if _, ok := ifaces[name]; !ok {
				iface = &iwInterface{
					name: name,
				}
				ifaces[name] = iface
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

	var apIfaces []*iwInterface

	for _, iface := range ifaces {
		if strings.ToLower(iface.typ) == "ap" {
			apIfaces = append(apIfaces, iface)
		}
	}

	return apIfaces, nil
}

func parseIwStationStatistics(resp []byte) *stationStats {
	var stats stationStats

	sc := bufio.NewScanner(bytes.NewReader(resp))

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())

		switch {
		case strings.HasPrefix(line, "Station"):
			stats.addInt64(&stats.clients, 1)
		case strings.HasPrefix(line, "rx bytes:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.rxBytes, int64(v))
			}
		case strings.HasPrefix(line, "rx packets:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.rxPackets, int64(v))
			}
		case strings.HasPrefix(line, "tx bytes:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.txBytes, int64(v))
			}
		case strings.HasPrefix(line, "tx packets:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.txPackets, int64(v))
			}
		case strings.HasPrefix(line, "tx retries:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.txRetries, int64(v))
			}
		case strings.HasPrefix(line, "tx failed:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.txFailed, int64(v))
			}
		case strings.HasPrefix(line, "signal avg:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addInt64(&stats.signalAvg, int64(v))
			}
		case strings.HasPrefix(line, "tx bitrate:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addFloat64(&stats.txBitrate, v)
			}
		case strings.HasPrefix(line, "rx bitrate:"):
			if v, err := get3rdValue(line); err == nil {
				stats.addFloat64(&stats.rxBitrate, v)
			}
		}
	}

	return &stats
}

func get3rdValue(line string) (float64, error) {
	parts := strings.Fields(line)
	if len(parts) < 3 {
		return 0.0, errors.New("invalid format")
	}

	v := parts[2]

	if v == "-" {
		return 0.0, nil
	}
	value, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, errors.New("non-finite station value")
	}
	return value, nil
}

func (s *stationStats) addInt64(dst **int64, v int64) {
	if *dst == nil {
		*dst = new(int64)
	}
	**dst += v
}

func (s *stationStats) addFloat64(dst **float64, v float64) {
	if *dst == nil {
		*dst = new(float64)
	}
	**dst += v
}
