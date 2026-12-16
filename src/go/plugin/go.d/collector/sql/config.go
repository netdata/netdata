// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"regexp"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

const (
	modeColumns = "columns"
	modeKV      = "kv"
)

type Config struct {
	Name               string `yaml:"name,omitempty"                json:"name,omitempty"`
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`

	Driver    string           `yaml:"driver"     json:"driver"`
	DSN       string           `yaml:"dsn"        json:"dsn"`
	Timeout   confopt.Duration `yaml:"timeout"    json:"timeout"`
	CloudAuth cloudauth.Config `yaml:"cloud_auth" json:"cloud_auth"`

	StaticLabels map[string]string   `yaml:"static_labels,omitempty" json:"static_labels"`
	Queries      []QueryConfig       `yaml:"queries,omitempty"       json:"queries"`
	Metrics      []MetricBlockConfig `yaml:"metrics,omitempty"       json:"metrics"`
	Functions    []sqlfunc.Config    `yaml:"functions,omitempty"     json:"functions,omitempty"`
	FunctionOnly bool                `yaml:"function_only,omitempty" json:"function_only,omitempty"`
}

// QueryConfig is a reusable query. Metric blocks refer to it by ID.
type QueryConfig struct {
	ID    string `yaml:"id"    json:"id"`
	Query string `yaml:"query" json:"query"`
}

// MetricBlockConfig maps the rows of one query, reusable or inline, to charts.
type MetricBlockConfig struct {
	ID            string           `yaml:"id"                        json:"id"`
	QueryRef      string           `yaml:"query_ref,omitempty"       json:"query_ref"`
	Query         string           `yaml:"query,omitempty"           json:"query"`
	Mode          string           `yaml:"mode"                      json:"mode,omitempty"`
	KVMode        *KVModeConfig    `yaml:"kv_mode,omitempty"         json:"kv_mode"`
	LabelsFromRow []RowLabelConfig `yaml:"labels_from_row,omitempty" json:"labels_from_row"`
	Charts        []ChartConfig    `yaml:"charts,omitempty"          json:"charts"`
}

type KVModeConfig struct {
	NameCol  string `yaml:"name_col,omitempty"  json:"name_col"`
	ValueCol string `yaml:"value_col,omitempty" json:"value_col"`
}

type RowLabelConfig struct {
	Source string `yaml:"source" json:"source"`
	Name   string `yaml:"name"   json:"name"`
}

type ChartConfig struct {
	Title     string            `yaml:"title"     json:"title"`
	Context   string            `yaml:"context"   json:"context"`
	Family    string            `yaml:"family"    json:"family"`
	Type      string            `yaml:"type"      json:"type,omitempty"`
	Units     string            `yaml:"units"     json:"units"`
	Algorithm string            `yaml:"algorithm" json:"algorithm,omitempty"`
	Dims      []DimensionConfig `yaml:"dims"      json:"dims"`
}

// DimensionConfig reads a column in columns mode, or a key of the name column in kv mode.
type DimensionConfig struct {
	Name       string            `yaml:"name"                  json:"name"`
	Source     string            `yaml:"source"                json:"source"`
	StatusWhen *StatusWhenConfig `yaml:"status_when,omitempty" json:"status_when,omitempty"`
}

// StatusWhenConfig turns a value into 1 when the only configured condition holds.
type StatusWhenConfig struct {
	Equals string   `yaml:"equals,omitempty" json:"equals,omitempty"`
	In     []string `yaml:"in,omitempty"     json:"in,omitempty"`
	Match  string   `yaml:"match,omitempty"  json:"match,omitempty"`
}

func (m *MetricBlockConfig) hasQueryRef() bool {
	return strings.TrimSpace(m.QueryRef) != ""
}

// mode returns the normalized mode. It is empty when the option is not set, which reads
// columns.
func (m *MetricBlockConfig) mode() string {
	return strings.ToLower(strings.TrimSpace(m.Mode))
}

func (s *StatusWhenConfig) matcher() (func(value string) bool, error) {
	switch {
	case s.Equals != "":
		return func(value string) bool { return value == s.Equals }, nil
	case len(s.In) > 0:
		return func(value string) bool { return slices.Contains(s.In, value) }, nil
	}
	re, err := regexp.Compile(s.Match)
	if err != nil {
		return nil, err
	}
	return re.MatchString, nil
}
