// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestFieldType(t *testing.T) {
	tests := map[string]struct {
		databaseType string
		override     string
		want         funcapi.FieldType
	}{
		"MySQL name":            {databaseType: "DATETIME", want: funcapi.FieldTypeTimestamp},
		"MySQL unsigned name":   {databaseType: "UNSIGNED BIGINT", want: funcapi.FieldTypeInteger},
		"PostgreSQL name":       {databaseType: "timestamptz", want: funcapi.FieldTypeTimestamp},
		"SQL Server name":       {databaseType: "BIT", want: funcapi.FieldTypeBoolean},
		"Oracle name":           {databaseType: "NUMBER", want: funcapi.FieldTypeFloat},
		"any letter case":       {databaseType: "BigInt", want: funcapi.FieldTypeInteger},
		"unknown name":          {databaseType: "GEOMETRY", want: funcapi.FieldTypeString},
		"no name":               {want: funcapi.FieldTypeString},
		"override wins":         {databaseType: "BIGINT", override: "duration", want: funcapi.FieldTypeDuration},
		"override of no effect": {databaseType: "BIGINT", override: "integer", want: funcapi.FieldTypeInteger},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, fieldType(tc.databaseType, tc.override))
		})
	}
}

func TestBuildColumn(t *testing.T) {
	fn := Config{
		DefaultSort: "calls",
		Columns: map[string]ColumnConfig{
			"time": {
				Type:     "duration",
				Units:    "ms",
				Tooltip:  "Total time",
				Visible:  new(false),
				Sortable: new(false),
			},
			"user": {
				Units: "name",
			},
		},
	}
	ascending := fn
	ascending.DefaultSortDesc = new(false)

	tests := map[string]struct {
		fn           Config
		name         string
		databaseType string
		want         funcapi.Column
	}{
		"default sort column": {
			fn: fn, name: "calls", databaseType: "int8",
			want: funcapi.Column{
				Index:    3,
				Name:     "calls",
				Type:     funcapi.FieldTypeInteger,
				Visible:  true,
				Sortable: true,
				Sort:     funcapi.FieldSortDescending,
				Filter:   funcapi.FieldFilterRange,
				Summary:  funcapi.FieldSummarySum,
				ValueOptions: funcapi.ValueOptions{
					Transform: funcapi.FieldTransformNumber,
				},
			},
		},
		"default sort column, ascending": {
			fn: ascending, name: "calls", databaseType: "timestamp",
			want: funcapi.Column{
				Index:    3,
				Name:     "calls",
				Type:     funcapi.FieldTypeTimestamp,
				Visible:  true,
				Sortable: true,
				Sort:     funcapi.FieldSortAscending,
				Filter:   funcapi.FieldFilterRange,
				Summary:  funcapi.FieldSummaryMax,
				ValueOptions: funcapi.ValueOptions{
					Transform: funcapi.FieldTransformDatetime,
				},
			},
		},
		"all overrides": {
			fn: fn, name: "time", databaseType: "float8",
			want: funcapi.Column{
				Index:    3,
				Name:     "Total time",
				Type:     funcapi.FieldTypeDuration,
				Units:    "ms",
				Visible:  false,
				Sortable: false,
				Sort:     funcapi.FieldSortAscending,
				Filter:   funcapi.FieldFilterRange,
				Summary:  funcapi.FieldSummarySum,
				ValueOptions: funcapi.ValueOptions{
					Transform: funcapi.FieldTransformDuration,
				},
			},
		},
		"one override": {
			fn: fn, name: "user", databaseType: "text",
			want: funcapi.Column{
				Index:    3,
				Name:     "user",
				Type:     funcapi.FieldTypeString,
				Units:    "name",
				Visible:  true,
				Sortable: true,
				Sort:     funcapi.FieldSortAscending,
				Filter:   funcapi.FieldFilterMultiselect,
				Summary:  funcapi.FieldSummaryCount,
				ValueOptions: funcapi.ValueOptions{
					Transform: funcapi.FieldTransformNone,
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want.BuildColumn(), buildColumn(3, tc.name, tc.databaseType, tc.fn))
		})
	}
}

func TestNormalizeValue(t *testing.T) {
	ts := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)

	tests := map[string]struct {
		value any
		want  any
	}{
		"nil":     {value: nil, want: nil},
		"string":  {value: "hello", want: "hello"},
		"bytes":   {value: []byte("hello"), want: "hello"},
		"bool":    {value: true, want: true},
		"int":     {value: 42, want: int64(42)},
		"int32":   {value: int32(42), want: int64(42)},
		"int64":   {value: int64(42), want: int64(42)},
		"float32": {value: float32(0.5), want: 0.5},
		"float64": {value: 3.14, want: 3.14},
		"time":    {value: ts, want: ts.UnixMilli()},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeValue(tc.value))
		})
	}
}
