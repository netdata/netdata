// SPDX-License-Identifier: GPL-3.0-or-later

package logs

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testCSVConfig = CSVConfig{
	Delimiter: " ",
	Format:    "$A %B",
}

func TestNewCSVParser(t *testing.T) {
	tests := []struct {
		name    string
		format  string
		wantErr bool
	}{
		{name: "valid format", format: "$A $B"},
		{name: "empty format", wantErr: true},
		{name: "bad format: csv read error", format: "$A $B \"$C", wantErr: true},
		{name: "bad format: duplicate fields", format: "$A $A", wantErr: true},
		{name: "bad format: zero fields", format: "!A !B", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testCSVConfig
			c.Format = tt.format
			p, err := NewCSVParser(c, nil)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, p)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, p)
			}
		})
	}
}

func TestNewCSVFormat(t *testing.T) {
	tests := []struct {
		format     string
		wantFormat csvFormat
		wantErr    bool
	}{
		{format: "$A $B", wantFormat: csvFormat{maxIndex: 1, fields: []csvField{{"$A", 0}, {"$B", 1}}}},
		{format: "$A $B !C $E", wantFormat: csvFormat{maxIndex: 3, fields: []csvField{{"$A", 0}, {"$B", 1}, {"$E", 3}}}},
		{format: "!A !B !C $E", wantFormat: csvFormat{maxIndex: 3, fields: []csvField{{"$E", 3}}}},
		{format: "$A $OFFSET $B", wantFormat: csvFormat{maxIndex: 3, fields: []csvField{{"$A", 0}, {"$B", 3}}}},
		{format: "$A $OFFSET $B $OFFSET !A", wantFormat: csvFormat{maxIndex: 3, fields: []csvField{{"$A", 0}, {"$B", 3}}}},
		{format: "$A $OFFSET $OFFSET $B", wantFormat: csvFormat{maxIndex: 5, fields: []csvField{{"$A", 0}, {"$B", 5}}}},
		{format: "$OFFSET $A $OFFSET $B", wantFormat: csvFormat{maxIndex: 5, fields: []csvField{{"$A", 2}, {"$B", 5}}}},
		{format: "$A \"$A", wantErr: true},
		{format: "$A $A", wantErr: true},
		{format: "!A !A", wantErr: true},
		{format: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			c := testCSVConfig
			c.Format = tt.format
			c.CheckField = testCheckCSVFormatField
			tt.wantFormat.raw = tt.format

			f, err := newCSVFormat(c)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, f)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.wantFormat, *f)
			}
		})
	}
}

func TestCSVParser_ReadLine(t *testing.T) {
	tests := []struct {
		name         string
		row          string
		format       string
		wantErr      bool
		wantParseErr bool
	}{
		{name: "match and no error", row: "1 2 3", format: `$A $B $C`},
		{name: "match but error on assigning", row: "1 2 3", format: `$A $B $ERR`, wantErr: true, wantParseErr: true},
		{name: "not match", row: "1 2 3", format: `$A $B $C $d`, wantErr: true, wantParseErr: true},
		{name: "error on reading csv.Err", row: "1 2\"3", format: `$A $B $C`, wantErr: true, wantParseErr: true},
		{name: "error on reading EOF", row: "", format: `$A $B $C`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var line logLine
			r := strings.NewReader(tt.row)
			c := testCSVConfig
			c.Format = tt.format
			p, err := NewCSVParser(c, r)
			require.NoError(t, err)

			err = p.ReadLine(&line)

			if tt.wantErr {
				require.Error(t, err)
				if tt.wantParseErr {
					assert.True(t, IsParseError(err))
				} else {
					assert.False(t, IsParseError(err))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCSVParser_ReadLine_keepsLinesApart(t *testing.T) {
	const next = "3 4\n"

	tests := map[string]struct {
		lines      string
		lazyQuotes bool
		want       []string // the value of $B, or "unmatched"
	}{
		"quote that is not closed": {
			lines: "1 \"2\n" + next,
			want:  []string{"unmatched", "4"},
		},
		"quote that the next line closes": {
			lines: "1 \"2\n3 4\"\n" + next,
			want:  []string{"unmatched", "unmatched", "4"},
		},
		"quote that is not closed, lazy": {
			lines:      "1 \"2\n" + next,
			lazyQuotes: true,
			want:       []string{"2\n", "4"},
		},
		"quote inside a field, lazy": {
			lines:      "1 a\"b\n" + next,
			lazyQuotes: true,
			want:       []string{"a\"b", "4"},
		},
		"empty lines": {
			lines: "\n\r\n1 2\n\n" + next + "\n",
			want:  []string{"2", "4"},
		},
		"no line end": {
			lines: "1 2\n3 4",
			want:  []string{"2", "4"},
		},
		"longer than the buffers": {
			lines: "1 " + strings.Repeat("2", 10_000) + "\n" + next,
			want:  []string{strings.Repeat("2", 10_000), "4"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			config := CSVConfig{
				Format:          "$A $B",
				Delimiter:       " ",
				FieldsPerRecord: -1,
				LazyQuotes:      test.lazyQuotes,
			}
			parser, err := NewCSVParser(config, iotest.HalfReader(strings.NewReader(test.lines)))
			require.NoError(t, err)

			var got []string
			for {
				line := csvFieldB("")
				err := parser.ReadLine(&line)
				if errors.Is(err, io.EOF) {
					break
				}
				if IsParseError(err) {
					line = "unmatched"
				} else {
					require.NoError(t, err)
				}
				got = append(got, string(line))
			}

			assert.Equal(t, test.want, got)
		})
	}
}

// A log reader returns io.EOF at the end of the file, and more data later.
func TestCSVParser_ReadLine_continuesAfterEOF(t *testing.T) {
	var file bytes.Buffer
	parser, err := NewCSVParser(CSVConfig{Format: "$A $B", Delimiter: " "}, &file)
	require.NoError(t, err)

	for _, want := range []string{"2", "4"} {
		var line csvFieldB
		require.ErrorIs(t, parser.ReadLine(&line), io.EOF)

		file.WriteString("1 " + want + "\n")

		require.NoError(t, parser.ReadLine(&line))
		assert.Equal(t, want, string(line))
	}
}

type csvFieldB string

func (f *csvFieldB) Assign(name, value string) error {
	if name == "$B" {
		*f = csvFieldB(value)
	}
	return nil
}

func TestCSVParser_Parse(t *testing.T) {
	tests := []struct {
		name    string
		row     string
		format  string
		wantErr bool
	}{
		{name: "match and no error", row: "1 2 3", format: `$A $B $C`},
		{name: "match but error on assigning", row: "1 2 3", format: `$A $B $ERR`, wantErr: true},
		{name: "not match", row: "1 2 3", format: `$A $B $C $d`, wantErr: true},
		{name: "error on reading csv.Err", row: "1 2\"3", format: `$A $B $C`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var line logLine
			r := strings.NewReader(tt.row)
			c := testCSVConfig
			c.Format = tt.format
			p, err := NewCSVParser(c, r)
			require.NoError(t, err)

			err = p.ReadLine(&line)

			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, IsParseError(err))
			} else {
				assert.NoError(t, err)
			}
		})
	}

}

func TestCSVParser_Info(t *testing.T) {
	p, err := NewCSVParser(testCSVConfig, nil)
	require.NoError(t, err)
	assert.NotZero(t, p.Info())
}

func testCheckCSVFormatField(name string) (newName string, offset int, valid bool) {
	if len(name) < 2 || !strings.HasPrefix(name, "$") {
		return "", 0, false
	}
	if name == "$OFFSET" {
		return "", 1, false
	}
	return name, 0, true
}
