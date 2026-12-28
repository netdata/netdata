// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestLogLine_Assign(t *testing.T) {
	keep := func(set func(line *logLine, value string)) func(string) logLine {
		return func(value string) logLine {
			line := newEmptyLogLine()
			set(line, value)
			return *line
		}
	}
	ignore := func(string) logLine { return emptyLogLine }

	tests := map[string]struct {
		field  string
		values []string
		want   func(value string) logLine
	}{
		"client addresses": {
			field:  fieldClientAddr,
			values: []string{"192.0.2.1", "2001:db8::1", "client.example.com"},
			want:   keep(func(line *logLine, value string) { line.clientAddr = value }),
		},
		"server addresses": {
			field:  fieldServerAddr,
			values: []string{"192.0.2.1", "2001:db8::1", "www.example.com", "parent_1"},
			want:   keep(func(line *logLine, value string) { line.serverAddr = value }),
		},
		"cache codes": {
			field: fieldCacheCode,
			values: []string{
				"TCP_MISS", "TCP_CF_MISS_TIMEDOUT_ABORTED", "UDP_MISS_NOFETCH", "NONE", "NONE_ABORTED", "NONE_NONE", "TAG_NONE",
			},
			want: keep(func(line *logLine, value string) { line.cacheCode = value }),
		},
		"hierarchy codes": {
			field:  fieldHierCode,
			values: []string{"HIER_DIRECT", "FIRSTUP_PARENT", "PINNED", "TIMEOUT_HIER_DIRECT", "TIMEOUT_CARP"},
			want:   keep(func(line *logLine, value string) { line.hierCode = value }),
		},
		"known methods": {
			field:  fieldReqMethod,
			values: []string{"GET", "CONNECT", "PROPPATCH", "VERSION-CONTROL", "ICP_QUERY", "HTCP_TST", "NONE"},
			want:   keep(func(line *logLine, value string) { line.reqMethod = value }),
		},
		"unknown methods": {
			field:  fieldReqMethod,
			values: []string{"FOO", "get", "M-SEARCH", "X1", "1GET", "_X", "a.b"},
			want:   ignore,
		},
		"MIME type with a subtype": {
			field:  fieldMimeType,
			values: []string{"text/html", "text/html;charset=utf-8", "text"},
			want:   keep(func(line *logLine, _ string) { line.mimeType = "text" }),
		},
		"unknown MIME types": {
			field:  fieldMimeType,
			values: []string{"example/example", "jpg", ":", "/"},
			want:   ignore,
		},
		"result code": {
			field:  fieldResultCode,
			values: []string{"TCP_MISS/200"},
			want:   keep(func(line *logLine, _ string) { line.cacheCode, line.httpCode = "TCP_MISS", 200 }),
		},
		"hierarchy with a server": {
			field:  fieldHierarchy,
			values: []string{"HIER_DIRECT/192.0.2.1"},
			want:   keep(func(line *logLine, _ string) { line.hierCode, line.serverAddr = "HIER_DIRECT", "192.0.2.1" }),
		},
		"hierarchy without a server": {
			field:  fieldHierarchy,
			values: []string{"HIER_NONE/-"},
			want:   keep(func(line *logLine, _ string) { line.hierCode = "HIER_NONE" }),
		},
		"more than 32 bits": {
			field:  fieldRespSize,
			values: []string{"5000000000"},
			want:   keep(func(line *logLine, _ string) { line.respSize = 5_000_000_000 }),
		},
		"zeros": {
			field:  fieldHTTPCode,
			values: []string{"0", "000"},
			want:   keep(func(line *logLine, _ string) { line.httpCode = 0 }),
		},
		"unknown HTTP codes": {
			field:  fieldHTTPCode,
			values: []string{"042", "604", "999"},
			want:   ignore,
		},
		"unknown field": {
			field:  "url",
			values: []string{"http://example.com/"},
			want:   ignore,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			for _, value := range test.values {
				line := newEmptyLogLine()

				require.NoErrorf(t, line.Assign(test.field, value), "value '%s'", value)

				assert.Equalf(t, test.want(value), *line, "value '%s'", value)
			}
		})
	}
}

func TestLogLine_Assign_noValue(t *testing.T) {
	for _, field := range []string{
		fieldRespTime, fieldClientAddr, fieldCacheCode, fieldHTTPCode, fieldRespSize, fieldReqMethod, fieldHierCode,
		fieldServerAddr, fieldMimeType, fieldResultCode, fieldHierarchy,
	} {
		t.Run(field, func(t *testing.T) {
			line := newEmptyLogLine()

			require.NoError(t, line.Assign(field, ""))
			require.NoError(t, line.Assign(field, "-"))

			assert.True(t, line.empty())
		})
	}
}

func TestLogLine_Assign_formatDoesNotFit(t *testing.T) {
	tests := map[string]struct {
		field   string
		values  []string
		wantErr error
	}{
		"response time": {
			field:   fieldRespTime,
			values:  []string{"-1", "0.5", "GET"},
			wantErr: errBadRespTime,
		},
		"response size": {
			field:   fieldRespSize,
			values:  []string{"-1", "0.5", "GET"},
			wantErr: errBadRespSize,
		},
		"HTTP code": {
			field:   fieldHTTPCode,
			values:  []string{"1", "99", "1000", "-12", "TCP_MISS"},
			wantErr: errBadHTTPCode,
		},
		"cache code": {
			field:   fieldCacheCode,
			values:  []string{"TCP", "UDP_", "TCP_MISS ABORTED", "tcp_miss", "HIER_NONE", "200"},
			wantErr: errBadCacheCode,
		},
		"hierarchy code": {
			field:   fieldHierCode,
			values:  []string{"200", "hier_none", "text/html", "ZZZZ", "HIER_ZZZZ", "TIMEOUT_"},
			wantErr: errBadHierCode,
		},
		"method": {
			field:   fieldReqMethod,
			values:  []string{"200", "http://example.com/", `"GET`},
			wantErr: errBadReqMethod,
		},
		"result code": {
			field:   fieldResultCode,
			values:  []string{"TCP_MISS", "/200", "TCP_MISS:200"},
			wantErr: errBadResultCode,
		},
		"cache code in the result code": {
			field:   fieldResultCode,
			values:  []string{"GET/200"},
			wantErr: errBadCacheCode,
		},
		"HTTP code in the result code": {
			field:   fieldResultCode,
			values:  []string{"TCP_MISS/1"},
			wantErr: errBadHTTPCode,
		},
		"hierarchy": {
			field:   fieldHierarchy,
			values:  []string{"HIER_NONE", "/192.0.2.1", "HIER_NONE:-"},
			wantErr: errBadHierarchy,
		},
		"hierarchy code in the hierarchy": {
			field:   fieldHierarchy,
			values:  []string{"text/html"},
			wantErr: errBadHierCode,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			for _, value := range test.values {
				assert.ErrorIsf(t, newEmptyLogLine().Assign(test.field, value), test.wantErr, "value '%s'", value)
			}
		})
	}
}

func TestLogLine_verify(t *testing.T) {
	tests := map[string]struct {
		fields  map[string]string
		wantErr error
	}{
		"addresses": {
			fields: map[string]string{fieldClientAddr: "192.0.2.1", fieldServerAddr: "2001:db8::1"},
		},
		"names": {
			fields: map[string]string{fieldClientAddr: "client.example.com", fieldServerAddr: "parent_1"},
		},
		"no addresses": {
			fields: map[string]string{fieldRespTime: "0"},
		},
		"no known fields": {
			fields:  map[string]string{"url": "http://example.com/"},
			wantErr: errEmptyLine,
		},
		"URL in the place of the client address": {
			fields:  map[string]string{fieldClientAddr: "http://example.com/"},
			wantErr: errBadClientAddr,
		},
		"text in the place of the server address": {
			fields:  map[string]string{fieldServerAddr: "not an address"},
			wantErr: errBadServerAddr,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			line := newEmptyLogLine()
			for field, value := range test.fields {
				require.NoError(t, line.Assign(field, value))
			}

			assert.ErrorIs(t, line.verify(), test.wantErr)
		})
	}
}

func TestLogLine_errorsOmitTheValue(t *testing.T) {
	const marker = "SYNTHETIC_SOURCE_MARKER"

	collecttest.TestLogLineAssignmentDiagnostics(t, func() logs.LogLine { return newEmptyLogLine() },
		checkCSVFormatField, fieldRespTime, marker, errBadRespTime)

	line := newEmptyLogLine()
	require.NoError(t, line.Assign(fieldServerAddr, marker+" invalid"))
	collecttest.AssertErrorOmits(t, line.verify(), marker)
}
