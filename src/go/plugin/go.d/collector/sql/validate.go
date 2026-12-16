// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Each validate method reports all problems of its part. The at argument locates the part in
// the configuration, for example "metrics[2].charts[1]". Positions count from 1.

func (c *Config) validate() error {
	errs := []error{
		c.validateConnection(),
		c.validateFunctionOnly(),
	}

	queryIDs := make(map[string]bool)
	for i, query := range c.Queries {
		at := fmt.Sprintf("queries[%d]", i+1)
		errs = append(errs, query.validate(at), checkUniqueID(queryIDs, at, query.ID))
	}
	for i, block := range c.Metrics {
		errs = append(errs, block.validate(fmt.Sprintf("metrics[%d]", i+1), queryIDs))
	}

	functionIDs := make(map[string]bool)
	for i, function := range c.Functions {
		at := fmt.Sprintf("functions[%d]", i+1)
		errs = append(errs, function.Validate(at), checkUniqueID(functionIDs, at, function.ID))
	}

	return errors.Join(errs...)
}

func (c *Config) validateConnection() error {
	var errs []error

	if c.Driver == "" {
		errs = append(errs, errors.New("driver required"))
	} else if !slices.Contains(supportedDrivers, c.Driver) {
		errs = append(errs, fmt.Errorf("unsupported driver %q", c.Driver))
	}
	if c.DSN == "" {
		errs = append(errs, errors.New("dsn required"))
	}

	errs = append(errs, c.CloudAuth.Validate())
	if c.CloudAuth.IsEnabled() && !slices.Contains(cloudAuthDrivers, c.Driver) {
		errs = append(errs, fmt.Errorf("cloud_auth.provider %q is supported only for drivers %s",
			c.CloudAuth.ProviderName(), strings.Join(cloudAuthDrivers, ", ")))
	}

	return errors.Join(errs...)
}

func (c *Config) validateFunctionOnly() error {
	if !c.FunctionOnly {
		if len(c.Metrics) == 0 {
			return errors.New("metrics required (or set function_only: true)")
		}
		return nil
	}

	var errs []error
	if len(c.Metrics) > 0 {
		errs = append(errs, errors.New("function_only is set but metrics are defined"))
	}
	if len(c.Functions) == 0 {
		errs = append(errs, errors.New("function_only is set but no functions defined"))
	}
	return errors.Join(errs...)
}

// checkUniqueID ignores an empty ID, which is reported as missing.
func checkUniqueID(seen map[string]bool, at, id string) error {
	if id == "" {
		return nil
	}
	if seen[id] {
		return fmt.Errorf("%s duplicate id %q", at, id)
	}
	seen[id] = true
	return nil
}

func (q QueryConfig) validate(at string) error {
	var errs []error
	if q.ID == "" {
		errs = append(errs, fmt.Errorf("%s missing id", at))
	}
	if q.Query == "" {
		errs = append(errs, fmt.Errorf("%s missing query", at))
	}
	return errors.Join(errs...)
}

func (m MetricBlockConfig) validate(at string, queryIDs map[string]bool) error {
	var errs []error

	if m.ID == "" {
		errs = append(errs, fmt.Errorf("%s missing id", at))
	}

	hasQuery := strings.TrimSpace(m.Query) != ""
	switch {
	case m.hasQueryRef() && hasQuery:
		errs = append(errs, fmt.Errorf("%s must set exactly one of query_ref or query, not both", at))
	case !m.hasQueryRef() && !hasQuery:
		errs = append(errs, fmt.Errorf("%s must set exactly one of query_ref or query", at))
	case m.hasQueryRef() && !queryIDs[m.QueryRef]:
		errs = append(errs, fmt.Errorf("%s query_ref %q not found in queries", at, m.QueryRef))
	}

	switch m.mode() {
	case modeColumns, "":
	case modeKV:
		errs = append(errs, m.KVMode.validate(at))
	default:
		errs = append(errs, fmt.Errorf("%s invalid mode %q (expected: columns|kv)", at, m.Mode))
	}

	for i, label := range m.LabelsFromRow {
		errs = append(errs, label.validate(fmt.Sprintf("%s.labels_from_row[%d]", at, i+1)))
	}

	if len(m.Charts) == 0 {
		errs = append(errs, fmt.Errorf("%s missing charts", at))
	}
	for i, chart := range m.Charts {
		chartAt := fmt.Sprintf("%s.charts[%d]", at, i+1)
		errs = append(errs, chart.validate(chartAt))
		for j, dim := range chart.Dims {
			errs = append(errs, m.validateDimensionSource(fmt.Sprintf("%s.dims[%d]", chartAt, j+1), dim))
		}
	}

	return errors.Join(errs...)
}

// validateDimensionSource catches a source that names a column with another role. It skips a
// block without an explicit mode: such a job may read a dimension from a label column.
func (m MetricBlockConfig) validateDimensionSource(at string, dim DimensionConfig) error {
	switch m.mode() {
	case modeColumns:
		for _, label := range m.LabelsFromRow {
			if label.Source != "" && strings.EqualFold(label.Source, dim.Source) {
				return fmt.Errorf("%s source %q conflicts with labels_from_row source", at, dim.Source)
			}
		}
	case modeKV:
		if m.KVMode != nil && strings.EqualFold(m.KVMode.ValueCol, dim.Source) {
			return fmt.Errorf("%s source %q equals kv_mode.value_col; source must be a key from kv_mode.name_col",
				at, dim.Source)
		}
	}
	return nil
}

func (kv *KVModeConfig) validate(at string) error {
	if kv == nil {
		return fmt.Errorf("%s kv mode requires kv_mode to be defined", at)
	}

	var errs []error
	if strings.TrimSpace(kv.NameCol) == "" {
		errs = append(errs, fmt.Errorf("%s kv_mode.name_col is required in kv mode", at))
	}
	if strings.TrimSpace(kv.ValueCol) == "" {
		errs = append(errs, fmt.Errorf("%s kv_mode.value_col is required in kv mode", at))
	}
	if strings.EqualFold(kv.NameCol, kv.ValueCol) {
		errs = append(errs, fmt.Errorf("%s kv_mode.name_col must differ from kv_mode.value_col", at))
	}
	return errors.Join(errs...)
}

func (l RowLabelConfig) validate(at string) error {
	var errs []error
	if l.Source == "" {
		errs = append(errs, fmt.Errorf("%s missing source", at))
	}
	if l.Name == "" {
		errs = append(errs, fmt.Errorf("%s missing name", at))
	}
	return errors.Join(errs...)
}

func (ch ChartConfig) validate(at string) error {
	var errs []error

	for _, field := range []struct{ name, value string }{
		{"context", ch.Context},
		{"title", ch.Title},
		{"family", ch.Family},
		{"units", ch.Units},
	} {
		if strings.TrimSpace(field.value) == "" {
			errs = append(errs, fmt.Errorf("%s missing %s", at, field.name))
		}
	}

	if len(ch.Dims) == 0 {
		errs = append(errs, fmt.Errorf("%s missing dims", at))
	}
	seen := make(map[string]bool)
	for i, dim := range ch.Dims {
		errs = append(errs, dim.validate(fmt.Sprintf("%s.dims[%d]", at, i+1)))

		name := strings.ToLower(dim.Name)
		if name != "" && seen[name] {
			errs = append(errs, fmt.Errorf("%s duplicate dim name %q", at, dim.Name))
		}
		seen[name] = true
	}

	return errors.Join(errs...)
}

func (d DimensionConfig) validate(at string) error {
	var errs []error
	if strings.TrimSpace(d.Name) == "" {
		errs = append(errs, fmt.Errorf("%s missing name", at))
	}
	if strings.TrimSpace(d.Source) == "" {
		errs = append(errs, fmt.Errorf("%s missing source", at))
	}
	if d.StatusWhen != nil {
		errs = append(errs, d.StatusWhen.validate(at+".status_when"))
	}
	return errors.Join(errs...)
}

func (s *StatusWhenConfig) validate(at string) error {
	var conditions int
	for _, set := range []bool{s.Equals != "", len(s.In) > 0, strings.TrimSpace(s.Match) != ""} {
		if set {
			conditions++
		}
	}
	if conditions != 1 {
		return fmt.Errorf("%s must set exactly one of equals, in or match", at)
	}

	if _, err := s.matcher(); err != nil {
		return fmt.Errorf("%s.match: %w", at, err)
	}
	return nil
}
