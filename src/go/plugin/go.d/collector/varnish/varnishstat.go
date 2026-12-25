// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var errNoStats = errors.New("no known statistics in the varnishstat output")

// stats holds the fields of one varnishstat report. A field the report does not have is NaN.
type stats struct {
	main     fieldValues
	mgt      fieldValues
	backends map[string]fieldValues // by "<vcl>.<backend>"
	storages map[string]fieldValues // by "<type>.<storage>"
}

type fieldValues map[string]metrix.SampleValue

func newFieldValues(fields []string) fieldValues {
	values := make(fieldValues, len(fields))
	for _, field := range fields {
		values[field] = math.NaN()
	}
	return values
}

// set stores the value of a known field and reports whether the field is known.
func (v fieldValues) set(field string, value float64) bool {
	if _, ok := v[field]; !ok {
		return false
	}
	v[field] = value
	return true
}

// parseVarnishstat reads the output of `varnishstat -1`. Each line has the name of a statistic, its value, its rate
// per second (a dot for gauges) and its description.
func parseVarnishstat(output []byte) (*stats, error) {
	s := &stats{
		main:     newFieldValues(mainFields),
		mgt:      newFieldValues(mgtFields),
		backends: make(map[string]fieldValues),
		storages: make(map[string]fieldValues),
	}

	var found bool
	for line := range strings.Lines(string(output)) {
		columns := strings.Fields(line)
		if len(columns) < 4 {
			continue
		}
		value, err := strconv.ParseInt(columns[1], 10, 64)
		if err != nil {
			continue
		}
		if s.set(columns[0], float64(value)) {
			found = true
		}
	}

	if !found {
		return nil, errNoStats
	}
	return s, nil
}

// set stores the value of a known statistic and reports whether the statistic is known.
func (s *stats) set(name string, value float64) bool {
	group, field, ok := strings.Cut(name, ".")
	if !ok {
		return false
	}

	switch group {
	case "MAIN":
		return s.main.set(field, value)
	case "MGT":
		return s.mgt.set(field, value)
	case "SMA", "SMF", "MSE":
		// <type>.<storage>.<field>
		storage, field, ok := strings.Cut(field, ".")
		if !ok || storage == "" || !slices.Contains(storageFields, field) {
			return false
		}
		return instanceValues(s.storages, group+"."+storage, storageFields).set(field, value)
	case "VBE":
		// VBE.<vcl>.<backend>.<field>. Varnish 4.0 names backends without the VCL, which does not match.
		vcl, rest, ok := strings.Cut(field, ".")
		if !ok || vcl == "" {
			return false
		}
		backend, field, ok := strings.Cut(rest, ".")
		if !ok || backend == "" || !slices.Contains(backendFields, field) {
			return false
		}
		return instanceValues(s.backends, vcl+"."+backend, backendFields).set(field, value)
	default:
		return false
	}
}

func instanceValues(instances map[string]fieldValues, instance string, fields []string) fieldValues {
	values, ok := instances[instance]
	if !ok {
		values = newFieldValues(fields)
		instances[instance] = values
	}
	return values
}
