// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"encoding/binary"
	"math"
)

// Byte orders are named by where the bytes of the 32-bit value 0xAABBCCDD are on the wire. Modbus defines only the
// order within a register (ABCD); vendors differ in the order of registers.
const (
	orderABCD = "ABCD"
	orderCDAB = "CDAB"
	orderBADC = "BADC"
	orderDCBA = "DCBA"
)

// registerCount has the 16-bit registers each numeric type spans.
var registerCount = map[string]int{
	"int16":   1,
	"uint16":  1,
	"int32":   2,
	"uint32":  2,
	"float32": 2,
	"int64":   4,
	"uint64":  4,
	"float64": 4,
}

// decode converts the wire bytes of one value. It does not change data.
func decode(data []byte, valueType, order string) float64 {
	var buf [8]byte
	b := buf[:len(data)]
	for i := range data {
		b[wireIndex(i, len(data), order)] = data[i]
	}

	switch valueType {
	case "int16":
		return float64(int16(binary.BigEndian.Uint16(b)))
	case "uint16":
		return float64(binary.BigEndian.Uint16(b))
	case "int32":
		return float64(int32(binary.BigEndian.Uint32(b)))
	case "uint32":
		return float64(binary.BigEndian.Uint32(b))
	case "float32":
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case "int64":
		return float64(int64(binary.BigEndian.Uint64(b)))
	case "uint64":
		return float64(binary.BigEndian.Uint64(b))
	default: // float64: validate rejects anything else
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	}
}

// wireIndex returns the big-endian position of wire byte i of an n-byte value.
func wireIndex(i, n int, order string) int {
	switch order {
	case orderCDAB: // registers reversed
		return n - 2 - i&^1 + i&1
	case orderBADC: // bytes of each register swapped
		return i ^ 1
	case orderDCBA: // both
		return n - 1 - i
	default:
		return i
	}
}
