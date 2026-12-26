// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// isTemperatureSensor checks the family code, which is the first part of a 1-Wire device name such as 28-01204e9d2fa0.
func isTemperatureSensor(name string) bool {
	family, _, ok := strings.Cut(name, "-")
	if !ok {
		return false
	}
	// The families of the w1_therm kernel module (drivers/w1/slaves/w1_therm.c).
	switch family {
	case "10", // DS18S20
		"22", // DS1822
		"28", // DS18B20
		"3b", // DS1825
		"42": // DS28EA00
		return true
	default:
		return false
	}
}

func readTemperature(path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()

	return parseTemperature(file)
}

// parseTemperature returns the temperature in tenths of a degree Celsius. A w1_slave file has it at the end of the
// second line, in thousandths of a degree:
//
//	c7 00 4b 46 7f ff 0c 10 71 : crc=71 YES
//	c7 00 4b 46 7f ff 0c 10 71 t=12437
//
// Kernels before 5.8 end the first line of a failed reading with NO and still write a value, which is t=0 if the sensor
// does not answer. Later kernels leave the file empty.
//
// Errors do not include the content of the file.
func parseTemperature(r io.Reader) (int64, error) {
	sc := bufio.NewScanner(r)
	sc.Scan()
	failed := strings.HasSuffix(strings.TrimSpace(sc.Text()), "NO")
	sc.Scan()
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if failed {
		return 0, errors.New("failed reading in w1_slave")
	}

	_, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "t=")
	if !ok {
		return 0, errors.New("no temperature in w1_slave")
	}

	thousandths, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		reason := strconv.ErrSyntax
		if errors.Is(err, strconv.ErrRange) {
			reason = strconv.ErrRange
		}
		return 0, fmt.Errorf("invalid temperature in w1_slave: %w", reason)
	}

	return thousandths / 100, nil
}
