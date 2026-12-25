// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const precision = 10

func (c *Collector) readSensors(ctx context.Context) (map[string]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(c.SensorsPath)
	if err != nil {
		return nil, err
	}

	readings := make(map[string]float64)
	for _, de := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !isW1sensorDir(de.Name()) {
			c.Debugf("'%s' is not a w1sensor directory, skipping it", filepath.Join(c.SensorsPath, de.Name()))
			continue
		}

		filename := filepath.Join(c.SensorsPath, de.Name(), "w1_slave")

		temp, err := readW1sensorTemperature(filename)
		if err != nil {
			// ENOTDIR: the entry is a file. Its type is not checked in advance because sysfs lists sensors as symlinks.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				c.Debugf("'%s' doesn't have 'w1_slave', skipping it", filepath.Join(c.SensorsPath, de.Name()))
				continue
			}
			return readings, fmt.Errorf("failed to read temperature from '%s': %w", filename, err)
		}

		readings[de.Name()] = float64(temp)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(readings) == 0 {
		return nil, errors.New("no w1 sensors found")
	}
	return readings, nil
}

func readW1sensorTemperature(filename string) (int64, error) {
	file, err := os.Open(filename)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()

	sc := bufio.NewScanner(file)
	sc.Scan()
	// The second line displays the retained values along with a temperature in milli degrees Centigrade after t=.
	sc.Scan()

	_, tempStr, ok := strings.Cut(strings.TrimSpace(sc.Text()), "t=")
	if !ok {
		return 0, errors.New("no temperature found")
	}

	v, err := strconv.ParseInt(tempStr, 10, 64)
	if err != nil {
		reason := strconv.ErrSyntax
		if errors.Is(err, strconv.ErrRange) {
			reason = strconv.ErrRange
		}
		return 0, fmt.Errorf("invalid temperature: %w", reason)
	}

	return int64(float64(v) / 1000 * precision), nil
}

func isW1sensorDir(dirName string) bool {
	// Supported family members
	// Based on linux/drivers/w1/w1_family.h and w1/slaves/w1_therm.c
	for _, px := range []string{
		"10-", // W1_THERM_DS18S20
		"22-", // W1_THERM_DS1822
		"28-", // W1_THERM_DS18B20
		"3b-", // W1_THERM_DS1825
		"42-", // W1_THERM_DS28EA00
	} {
		if strings.HasPrefix(dirName, px) {
			return true
		}
	}
	return false
}
