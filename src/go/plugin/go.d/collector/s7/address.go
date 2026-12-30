// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// area is a memory area of the controller.
type area int

const (
	areaDB area = iota
	areaInput
	areaOutput
	areaMerker
)

// address is a parsed S7 address: a byte offset in an area and, for a bool, a bit of that byte.
type address struct {
	area  area
	db    int
	start int
	bit   int // -1 when the address is not a bit
	width int // bytes the notation names: B 1, W 2, D 4
}

// Siemens writes the same area with German or international letters: E or I for inputs, A or Q for outputs.
var (
	reDB     = regexp.MustCompile(`^DB(\d+)\.DB([XBWD])(\d+)(?:\.(\d+))?$`)
	reMemory = regexp.MustCompile(`^([EIAQM])([BWD]?)(\d+)(?:\.(\d+))?$`)

	areas  = map[string]area{"E": areaInput, "I": areaInput, "A": areaOutput, "Q": areaOutput, "M": areaMerker}
	widths = map[string]int{"X": 1, "": 1, "B": 1, "W": 2, "D": 4}
)

const (
	maxDB     = 65535
	maxOffset = 65535
)

func parseAddress(s string) (address, error) {
	s = strings.ToUpper(strings.ReplaceAll(s, " ", ""))
	a := address{bit: -1}
	var size, start, bit string

	if m := reDB.FindStringSubmatch(s); m != nil {
		db, err := strconv.Atoi(m[1])
		if err != nil || db < 1 || db > maxDB {
			return a, errors.New("the data block number must be between 1 and 65535")
		}
		a.area, a.db = areaDB, db
		size, start, bit = m[2], m[3], m[4]
	} else if m := reMemory.FindStringSubmatch(s); m != nil {
		a.area = areas[m[1]]
		size, start, bit = m[2], m[3], m[4]
	} else {
		return a, errors.New("expected an address such as DB10.DBD4, DB10.DBX2.0, MW20, M0.1, IB0 or QB0")
	}

	n, err := strconv.Atoi(start)
	if err != nil || n > maxOffset {
		return a, errors.New("the byte offset must be between 0 and 65535")
	}
	a.start, a.width = n, widths[size]

	isBit := size == "X" || size == ""
	if isBit != (bit != "") {
		return a, errors.New("a bit address needs a bit number, such as DB10.DBX2.0 or M0.1, and no other address has one")
	}
	if isBit {
		if a.bit, err = strconv.Atoi(bit); err != nil || a.bit > 7 {
			return a, errors.New("the bit must be between 0 and 7")
		}
	}
	return a, nil
}

// typeSize has the bytes of each type, by its name in TIA Portal and STEP 7.
var typeSize = map[string]int{
	"bool": 1, "byte": 1, "usint": 1, "sint": 1,
	"word": 2, "uint": 2, "int": 2,
	"dword": 4, "udint": 4, "dint": 4, "real": 4,
	"lword": 8, "ulint": 8, "lint": 8, "lreal": 8,
}

func (a address) defaultType() string {
	switch {
	case a.bit >= 0:
		return "bool"
	case a.width == 1:
		return "byte"
	case a.width == 2:
		return "word"
	}
	return "dword"
}

// checkType rejects a type that contradicts the address. An 8-byte type has no letter of its own, so it takes the
// byte notation.
func (a address) checkType(name string) error {
	size, ok := typeSize[name]
	if !ok {
		return fmt.Errorf("unknown 'type' %q", name)
	}
	if (name == "bool") != (a.bit >= 0) {
		return errors.New("type bool goes with a bit address, and only with one")
	}
	if want := a.width; size != want && !(size == 8 && want == 1) {
		return fmt.Errorf("type %s has %d bytes, but the address names %d", name, size, want)
	}
	if a.start+size-1 > maxOffset {
		return errors.New("the value ends after the last byte of the area")
	}
	return nil
}

// decode converts the bytes of one value. S7 controllers are big-endian.
func decode(b []byte, typeName string, bit int) float64 {
	switch typeName {
	case "bool":
		return float64(b[0] >> bit & 1)
	case "sint":
		return float64(int8(b[0]))
	case "int":
		return float64(int16(binary.BigEndian.Uint16(b)))
	case "word", "uint":
		return float64(binary.BigEndian.Uint16(b))
	case "dint":
		return float64(int32(binary.BigEndian.Uint32(b)))
	case "dword", "udint":
		return float64(binary.BigEndian.Uint32(b))
	case "real":
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case "lint":
		return float64(int64(binary.BigEndian.Uint64(b)))
	case "lword", "ulint":
		return float64(binary.BigEndian.Uint64(b))
	case "lreal":
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	}
	return float64(b[0]) // byte, usint
}
