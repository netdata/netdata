// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"strconv"
	"unicode/utf8"
)

const messageField = "MESSAGE"

var (
	errMissingTimestamp  = errors.New("entry timestamp is not set")
	errNegativeTimestamp = errors.New("negative timestamp")
)

// Fields builds one journal entry as FIELD=value payloads in a buffer reused across entries. Payloads stay valid
// until the next entry starts.
//
// Field values that contain a newline, NUL, DEL, another control byte other than tab, or invalid UTF-8 are stored
// in the journal's binary form, so they cannot inject journal fields (CWE-117). BinaryFields counts such values,
// except MESSAGE: it is free display text, where line breaks are expected.
//
// Field names are written as given. They MUST be valid journal field names: uppercase ASCII letters, digits and
// underscores, not starting with a digit, at most 64 bytes. An encoder that builds names from received data MUST
// sanitize them first.
type Fields struct {
	payloads [][]byte
	buf      []byte

	binaryFields int
	valueStart   int
	fieldStart   int
	countBinary  bool

	realtimeUsec  int64
	monotonicUsec int64
	timeSet       bool
}

// Reset clears the entry and keeps the buffers for reuse. The writer resets the fields before each Encode call.
func (f *Fields) Reset() {
	f.payloads = f.payloads[:0]
	f.buf = f.buf[:0]
	f.binaryFields = 0
	f.realtimeUsec, f.monotonicUsec, f.timeSet = 0, 0, false
}

// SetTimestamp sets the entry's realtime (Unix) and monotonic (boot) timestamps in microseconds. Every entry needs
// one.
func (f *Fields) SetTimestamp(realtimeUsec, monotonicUsec int64) {
	f.realtimeUsec, f.monotonicUsec, f.timeSet = realtimeUsec, monotonicUsec, true
}

// AddString appends a string field.
func (f *Fields) AddString(name, value string) {
	buf := f.Begin(name)
	buf = append(buf, value...)
	f.End(buf)
}

// AddInt appends a decimal integer field.
func (f *Fields) AddInt(name string, value int64) {
	buf := f.Begin(name)
	buf = strconv.AppendInt(buf, value, 10)
	f.end(buf, false)
}

// Begin starts a field whose value the caller appends to the returned buffer, for values built in place such as
// JSON. The caller MUST pass the grown buffer to End before adding another field.
func (f *Fields) Begin(name string) []byte {
	f.fieldStart = len(f.buf)
	f.countBinary = name != messageField
	f.buf = append(f.buf, name...)
	f.buf = append(f.buf, '=')
	f.valueStart = len(f.buf)
	return f.buf
}

// End commits the field started by Begin.
func (f *Fields) End(buf []byte) {
	f.end(buf, f.countBinary)
}

func (f *Fields) end(buf []byte, countBinary bool) {
	f.buf = buf
	if countBinary && fieldNeedsBinary(f.buf[f.valueStart:]) {
		f.binaryFields++
	}
	f.payloads = append(f.payloads, f.buf[f.fieldStart:])
}

// Payloads returns the entry's FIELD=value payloads in insertion order.
func (f *Fields) Payloads() [][]byte { return f.payloads }

// BinaryFields returns how many of the entry's values (MESSAGE excluded) need binary encoding.
func (f *Fields) BinaryFields() int { return f.binaryFields }

// fieldNeedsBinary reports whether the journal stores value in binary form instead of text.
func fieldNeedsBinary(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, b := range value {
		if b == '\n' || b == 0 || b == 0x7f {
			return true
		}
		if b < 0x20 && b != '\t' && b != ' ' {
			return true
		}
	}
	if !utf8.Valid(value) {
		return true
	}
	return false
}
