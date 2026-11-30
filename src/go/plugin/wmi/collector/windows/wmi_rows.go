// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"slices"
	"strconv"
	"strings"
)

// readUnsigned accepts the non-negative integers DCOM decodes and the decimal
// text WinRM returns.
func readUnsigned(value any) sample {
	switch v := value.(type) {
	case uint8:
		return sample{
			value: uint64(v),
			valid: true,
		}
	case uint16:
		return sample{
			value: uint64(v),
			valid: true,
		}
	case uint32:
		return sample{
			value: uint64(v),
			valid: true,
		}
	case uint64:
		return sample{
			value: v,
			valid: true,
		}
	case int8:
		return signedSample(int64(v))
	case int16:
		return signedSample(int64(v))
	case int32:
		return signedSample(int64(v))
	case int64:
		return signedSample(v)
	case string:
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return sample{
				value: n,
				valid: true,
			}
		}
	}
	return sample{}
}

// readProperty reads a property by its WMI name; the query transports return
// property names in lowercase.
func readProperty(row map[string]any, name string) sample {
	return readUnsigned(row[strings.ToLower(name)])
}

func signedSample(v int64) sample {
	if v < 0 {
		return sample{}
	}
	return sample{
		value: uint64(v),
		valid: true,
	}
}

func textProperty(row map[string]any, key string) string {
	v, _ := row[key].(string)
	return strings.TrimSpace(v)
}

// onlyRow returns the row of a single-instance reply and nil for any other count.
func onlyRow(rows []map[string]any) map[string]any {
	if len(rows) == 1 {
		return rows[0]
	}
	return nil
}

// rawCounter is a raw performance counter that feeds one chart dimension. The
// plugin reads the Win32_PerfRawData classes because the formatted classes
// describe only a moment around each query, not the interval between polls.
type rawCounter struct {
	property string
	metric   string
	// total marks a count since the counter started, whose rate Netdata charts.
	total bool
}

// counterQuery selects the leading properties and then the counters from a
// counter set's class.
func counterQuery(class string, counters []rawCounter, leading ...string) string {
	properties := slices.Clone(leading)
	for _, counter := range counters {
		properties = append(properties, counter.property)
	}
	return "SELECT " + strings.Join(properties, ", ") + " FROM " + class
}

// readCounters reads one instance's counters and reports whether any of them
// has a value.
func readCounters(row map[string]any, counters []rawCounter, values []sample) bool {
	var usable bool
	for i, counter := range counters {
		values[i] = readProperty(row, counter.property)
		usable = usable || values[i].valid
	}
	return usable
}

// readOneInstance reads the counters of a counter set that has exactly one
// instance and reports whether any of them has a value.
func readOneInstance(rows []map[string]any, counters []rawCounter, values []sample) bool {
	if len(rows) != 1 {
		return false
	}
	return readCounters(rows[0], counters, values)
}
