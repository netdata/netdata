// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFieldNeedsBinary(t *testing.T) {
	tests := map[string]struct {
		value []byte
		want  bool
	}{
		"plain text":           {value: []byte("hello world")},
		"address":              {value: []byte("127.0.0.1")},
		"interface name":       {value: []byte("GigabitEthernet0/1")},
		"OID":                  {value: []byte("1.3.6.1.4.1.9.9.315.0.1")},
		"JSON":                 {value: []byte(`{"key": "value"}`)},
		"tab and space":        {value: []byte{'\t', ' ', 'A'}},
		"empty":                {value: nil},
		"newline":              {value: []byte("hello\nworld"), want: true},
		"NUL":                  {value: []byte{0x48, 0x00, 0x49}, want: true},
		"control bytes":        {value: []byte{0x01, 0x02, 0x03}, want: true},
		"carriage return":      {value: []byte("a\rb"), want: true},
		"DEL":                  {value: []byte{0x7f}, want: true},
		"invalid UTF-8":        {value: []byte{0xff, 0xfe, 0xfd}, want: true},
		"CWE-117 field inject": {value: []byte("real_value\nFAKE_FIELD=spoofed\nANOTHER=more"), want: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, fieldNeedsBinary(tc.value))
		})
	}
}

func TestFieldsBuildEntry(t *testing.T) {
	var f Fields
	f.SetTimestamp(1_700_000_000_000_000, 42)
	f.AddString("MESSAGE", "line one\nline two")
	f.AddString("PRIORITY", "4")
	f.AddInt("EVENT_COUNT", -12)
	buf := f.Begin("EVENT_JSON")
	buf = append(buf, `{"a":1}`...)
	f.End(buf)
	buf = f.Begin("EVENT_PLAN")
	buf = append(buf, "Seq Scan\n  Filter"...)
	f.End(buf)
	f.AddString("EVENT_NOTE", "a\nFAKE=1")

	assert.Equal(t, []string{
		"MESSAGE=line one\nline two",
		"PRIORITY=4",
		"EVENT_COUNT=-12",
		`EVENT_JSON={"a":1}`,
		"EVENT_PLAN=Seq Scan\n  Filter",
		"EVENT_NOTE=a\nFAKE=1",
	}, payloadStrings(f.Payloads()))
	assert.Equal(t, 2, f.BinaryFields(), "binary values other than MESSAGE")
	assert.True(t, f.timeSet)
	assert.Equal(t, int64(1_700_000_000_000_000), f.realtimeUsec)
	assert.Equal(t, int64(42), f.monotonicUsec)

	f.Reset()
	assert.Empty(t, f.Payloads())
	assert.Zero(t, f.BinaryFields())
	assert.False(t, f.timeSet)

	f.AddString("PRIORITY", "6")
	assert.Equal(t, []string{"PRIORITY=6"}, payloadStrings(f.Payloads()))
}

func TestFieldsBinaryFieldsSkipsMessage(t *testing.T) {
	tests := map[string]struct {
		add  func(f *Fields)
		want int
	}{
		"MESSAGE string":     {add: func(f *Fields) { f.AddString("MESSAGE", "a\nb") }},
		"MESSAGE built":      {add: func(f *Fields) { f.End(append(f.Begin("MESSAGE"), "a\nb"...)) }},
		"other string":       {add: func(f *Fields) { f.AddString("EVENT_NOTE", "a\nb") }, want: 1},
		"other built":        {add: func(f *Fields) { f.End(append(f.Begin("EVENT_PLAN"), "a\nb"...)) }, want: 1},
		"built after string": {add: func(f *Fields) { f.AddString("MESSAGE", "m"); f.End(append(f.Begin("X"), 0)) }, want: 1},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var f Fields
			tc.add(&f)
			assert.Equal(t, tc.want, f.BinaryFields())
		})
	}
}

func payloadStrings(payloads [][]byte) []string {
	out := make([]string, 0, len(payloads))
	for _, p := range payloads {
		out = append(out, string(p))
	}
	return out
}
