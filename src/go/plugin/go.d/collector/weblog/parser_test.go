// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestCollector_newParser_auto(t *testing.T) {
	const (
		common      = `192.0.2.1 - - [22/Mar/2009:09:30:31 +0100] "GET / HTTP/1.0" 200 8674`
		vhostCommon = `test.example.com:80 ` + common
	)

	tests := map[string]struct {
		line          string
		wantParser    logs.Parser
		wantCSVFormat string
		wantErr       bool
	}{
		"csv vhost custom4": {
			line:          vhostCommon + ` "-" "-" 8674 0.123 0.123,0.321`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvVhostCustom4,
		},
		"csv vhost custom3": {
			line:          vhostCommon + ` "-" "-" 8674 0.123`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvVhostCustom3,
		},
		"csv vhost custom2": {
			line:          vhostCommon + ` 8674 0.123 0.123,0.321`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvVhostCustom2,
		},
		"csv vhost custom1": {
			line:          vhostCommon + ` 8674 0.123`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvVhostCustom1,
		},
		"csv vhost common": {
			line:          vhostCommon,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvVhostCommon,
		},
		"csv custom4": {
			line:          common + ` "-" "-" 8674 0.123 0.123,0.321`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvCustom4,
		},
		"csv custom3": {
			line:          common + ` "-" "-" 8674 0.123`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvCustom3,
		},
		"csv custom2": {
			line:          common + ` 8674 0.123 0.123,0.321`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvCustom2,
		},
		"csv custom1": {
			line:          common + ` 8674 0.123`,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvCustom1,
		},
		"csv common": {
			line:          common,
			wantParser:    &logs.CSVParser{},
			wantCSVFormat: csvCommon,
		},
		"csv with a separate port": {
			line:    `test.example.com 80 ` + common,
			wantErr: true,
		},
		"csv vhost without a port": {
			line:    `test.example.com ` + common,
			wantErr: true,
		},
		"ltsv": {
			line:       "host:test.example.com\trequest:GET / HTTP/1.0\tstatus:200",
			wantParser: &logs.LTSVParser{},
		},
		"json": {
			line:       `{"host": "example.com", "upstream_response_time": "0.776", "remote_addr": "192.0.2.1"}`,
			wantParser: &logs.JSONParser{},
		},
		"json with spaces around": {
			line:       ` {"host": "example.com"}	`,
			wantParser: &logs.JSONParser{},
		},
		"empty json": {
			line:       `{}`,
			wantParser: &logs.JSONParser{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			parser, err := New().newParser([]byte(test.line))

			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.IsType(t, test.wantParser, parser)
			if csv, ok := parser.(*logs.CSVParser); ok {
				assert.Equal(t, cleanCSVFormat(test.wantCSVFormat), csv.Config.Format)
			}
		})
	}
}
