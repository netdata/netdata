// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	devicesMethod = "devices"
	// A SMART log data unit is 1000 512-byte blocks (NVMe Base Specification).
	dataUnit = 1000 * 512
)

// fixtureRow is the row of a controller that reads testdata/<version>/nvme-smart-log.json.
func fixtureRow(version string, identity map[string]any) map[string]any {
	logs := map[string]map[string]any{
		"v2.3": {
			"Temperature":        int64(36), // 310 K
			"Used":               int64(2),
			"Data read":          int64(9898518 * dataUnit),
			"Data written":       int64(136157684 * dataUnit),
			"Power-on time":      int64(4974 * 3600),
			"Power cycles":       int64(64),
			"Unsafe shutdowns":   int64(39),
			"Error log entries":  int64(110),
			"Namespace capacity": int64(4000787030016),
		},
		"v2.11": {
			"Temperature":        int64(50), // 324 K
			"Used":               int64(30),
			"Data read":          int64(178037231 * dataUnit),
			"Data written":       int64(1928683480 * dataUnit),
			"Power-on time":      int64(24424 * 3600),
			"Power cycles":       int64(99),
			"Unsafe shutdowns":   int64(49),
			"Error log entries":  int64(212),
			"Namespace capacity": int64(4000787030016),
		},
	}
	row := map[string]any{
		"Health":             "OK",
		"Model":              "Seagate FireCuda 530 ZP4000GM30023",
		"Firmware":           "SU6SM001",
		"Namespaces":         int64(1),
		"Transport":          nil,
		"Address":            nil,
		"Available spare":    int64(100),
		"Spare threshold":    int64(5),
		"Media errors":       int64(0),
		"Warning temp time":  int64(0),
		"Critical temp time": int64(0),
		"Health log":         "read",
		"rowOptions":         map[string]any{"severity": "normal"},
	}
	maps.Copy(row, logs[version])
	maps.Copy(row, identity)
	return row
}

// unreadRow is a row whose health log was not read: identity kept, health cells empty.
func unreadRow(row map[string]any, healthLog string) map[string]any {
	unread := maps.Clone(row)
	for _, col := range []string{
		"Health", "Temperature", "Used", "Available spare", "Spare threshold", "Data read", "Data written",
		"Power-on time", "Power cycles", "Unsafe shutdowns", "Media errors", "Error log entries",
		"Warning temp time", "Critical temp time",
	} {
		unread[col] = nil
	}
	unread["Health log"] = healthLog
	unread["rowOptions"] = map[string]any{"severity": "warning"}
	return unread
}

func TestFunction_Devices(t *testing.T) {
	for name, test := range map[string]struct {
		version   string
		inventory string
		want      []map[string]any
	}{
		"nvme-cli 2.3 flat list": {
			version: "v2.3",
			want: []map[string]any{
				fixtureRow("v2.3", map[string]any{"Device": "nvme0", "Serial": "XXX00YYY"}),
				fixtureRow("v2.3", map[string]any{"Device": "nvme1", "Serial": "XXX01YYY"}),
			},
		},
		"nvme-cli 2.11 nested list": {
			version: "v2.11",
			want: []map[string]any{
				fixtureRow("v2.11", map[string]any{
					"Device":    "nvme0",
					"Serial":    "XXX02YYY",
					"Firmware":  "SU6SM005",
					"Transport": "pcie",
					"Address":   "0000:01:00.0",
				}),
				fixtureRow("v2.11", map[string]any{
					"Device":    "nvme1",
					"Serial":    "XXX00YYY",
					"Transport": "pcie",
					"Address":   "0000:81:00.0",
				}),
				fixtureRow("v2.11", map[string]any{
					"Device":    "nvme2",
					"Serial":    "7VS00KNX",
					"Transport": "pcie",
					"Address":   "0000:61:00.0",
				}),
			},
		},
		"namespaces of one controller": {
			version: "v2.3",
			inventory: `{"Devices":[
				{"DevicePath":"/dev/nvme0n1","ModelNumber":"M","SerialNumber":"S0","Firmware":"F","PhysicalSize":1000},
				{"DevicePath":"/dev/nvme0n2","ModelNumber":"M","SerialNumber":"S0","Firmware":"F","PhysicalSize":500},
				{"DevicePath":"/dev/nvme1n1","ModelNumber":"M","SerialNumber":"S1","Firmware":"F"}]}`,
			want: []map[string]any{
				fixtureRow("v2.3", map[string]any{
					"Device":             "nvme0",
					"Model":              "M",
					"Serial":             "S0",
					"Firmware":           "F",
					"Namespaces":         int64(2),
					"Namespace capacity": int64(1500),
				}),
				fixtureRow("v2.3", map[string]any{
					"Device":             "nvme1",
					"Model":              "M",
					"Serial":             "S1",
					"Firmware":           "F",
					"Namespace capacity": nil,
				}),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, cli := fixtureCollector(t, test.version, "nvme-smart-log.json")
			if test.inventory != "" {
				cli.inventory = []byte(test.inventory)
			}
			start := time.Now()
			require.NoError(t, collectCycle(t.Context(), c))
			end := time.Now()
			lists, reads := cli.lists, len(cli.reads)

			rows := devicesRows(t, c.funcRouter.Handle(t.Context(), devicesMethod, nil))

			for _, row := range rows {
				updated, ok := row["Updated"].(int64)
				require.True(t, ok, "Updated is a timestamp in milliseconds")
				assert.GreaterOrEqual(t, updated, start.UnixMilli())
				assert.LessOrEqual(t, updated, end.UnixMilli())
				delete(row, "Updated")
			}
			assert.Equal(t, test.want, rows)
			assert.Equal(t, lists, cli.lists, "the Function runs no nvme list")
			assert.Equal(t, reads, len(cli.reads), "the Function runs no nvme smart-log")
		})
	}
}

func TestFunction_EverySmartField(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1","ModelNumber":"M","SerialNumber":"S",
		"Firmware":"F","PhysicalSize":1000}]}`)
	// Distinct non-zero values, so a swapped field or a wrong unit shows.
	cli.log = []byte(`{"critical_warning":0,"temperature":300,"avail_spare":90,"spare_thresh":3,
		"percent_used":120,"data_units_read":2,"data_units_written":5,"power_cycles":17,"power_on_hours":19,
		"unsafe_shutdowns":23,"media_errors":7,"num_err_log_entries":29,"warning_temp_time":11,
		"critical_comp_time":13,"thm_temp1_trans_count":31,"thm_temp2_trans_count":37,
		"thm_temp1_total_time":41,"thm_temp2_total_time":43}`)
	require.NoError(t, collectCycle(t.Context(), c))

	// Units per the NVMe Base Specification: temperature in kelvins, data in units of
	// 1000 512-byte blocks, power-on in hours, the composite temperature times in minutes
	// and the thermal management times in seconds.
	assert.Equal(t, map[string]float64{
		"smart_temperature":                                  26,
		"smart_percentage_used":                              120,
		"smart_available_spare":                              90,
		"smart_data_units_read":                              2 * dataUnit,
		"smart_data_units_written":                           5 * dataUnit,
		"smart_power_cycles":                                 17,
		"smart_power_on_time":                                19 * 3600,
		"smart_unsafe_shutdowns":                             23,
		"smart_media_errors":                                 7,
		"smart_num_err_log_entries":                          29,
		"smart_warning_temp_time":                            11 * 60,
		"smart_critical_comp_time":                           13 * 60,
		"smart_thm_temp1_trans_count":                        31,
		"smart_thm_temp2_trans_count":                        37,
		"smart_thm_temp1_total_time":                         41,
		"smart_thm_temp2_total_time":                         43,
		"smart_critical_warning_available_spare":             0,
		"smart_critical_warning_temp_threshold":              0,
		"smart_critical_warning_nvm_subsystem_reliability":   0,
		"smart_critical_warning_read_only":                   0,
		"smart_critical_warning_volatile_mem_backup_failed":  0,
		"smart_critical_warning_persistent_memory_read_only": 0,
	}, seriesByDevice(c)["nvme0"], "charts")

	rows := devicesRows(t, c.funcRouter.Handle(t.Context(), devicesMethod, nil))
	require.Len(t, rows, 1)
	delete(rows[0], "Updated")
	assert.Equal(t, map[string]any{
		"Device":             "nvme0",
		"Health":             "OK",
		"Model":              "M",
		"Serial":             "S",
		"Firmware":           "F",
		"Namespace capacity": int64(1000),
		"Namespaces":         int64(1),
		"Transport":          nil,
		"Address":            nil,
		"Temperature":        int64(26),
		"Used":               int64(120),
		"Available spare":    int64(90),
		"Spare threshold":    int64(3),
		"Data read":          int64(2 * dataUnit),
		"Data written":       int64(5 * dataUnit),
		"Power-on time":      int64(19 * 3600),
		"Power cycles":       int64(17),
		"Unsafe shutdowns":   int64(23),
		"Media errors":       int64(7),
		"Error log entries":  int64(29),
		"Warning temp time":  int64(11 * 60),
		"Critical temp time": int64(13 * 60),
		"Health log":         "read",
		"rowOptions":         map[string]any{"severity": "normal"},
	}, rows[0], "table")
}

func TestFunction_HealthWarnings(t *testing.T) {
	for name, test := range map[string]struct {
		warning  string
		health   any
		severity string
	}{
		"none":            {warning: "0", health: "OK", severity: "normal"},
		"two warnings":    {warning: "9", health: "available spare, read-only", severity: "critical"},
		"all six":         {warning: "63", health: "available spare, temperature threshold, NVM subsystem reliability, read-only, volatile memory backup failed, persistent memory read-only", severity: "critical"},
		"nested":          {warning: `{"value":2}`, health: "temperature threshold", severity: "critical"},
		"reserved bit":    {warning: "64", health: "OK", severity: "normal"},
		"not a number":    {warning: `"n/a"`, health: nil, severity: "normal"},
		"reserved and on": {warning: "192", health: "OK", severity: "normal"},
	} {
		t.Run(name, func(t *testing.T) {
			c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
			cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1"}]}`)
			cli.log = []byte(`{"critical_warning":` + test.warning + `}`)
			require.NoError(t, collectCycle(t.Context(), c))

			rows := devicesRows(t, c.funcRouter.Handle(t.Context(), devicesMethod, nil))

			require.Len(t, rows, 1)
			assert.Equal(t, test.health, rows[0]["Health"])
			assert.Equal(t, map[string]any{"severity": test.severity}, rows[0]["rowOptions"])
		})
	}
}

func TestFunction_ReadFailures(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	nvme0 := fixtureRow("v2.3", map[string]any{"Device": "nvme0", "Serial": "XXX00YYY"})
	nvme1 := fixtureRow("v2.3", map[string]any{"Device": "nvme1", "Serial": "XXX01YYY"})
	rows := func() []map[string]any {
		rows := devicesRows(t, c.funcRouter.Handle(t.Context(), devicesMethod, nil))
		for _, row := range rows {
			delete(row, "Updated")
		}
		return rows
	}
	listedAt := func() time.Time {
		help := c.funcRouter.Handle(t.Context(), devicesMethod, nil).Help
		match := regexp.MustCompile(`listed at (\S+)\.`).FindStringSubmatch(help)
		require.Len(t, match, 2, "the help states when the controllers were listed: %s", help)
		at, err := time.Parse(time.RFC3339, match[1])
		require.NoError(t, err)
		return at
	}

	cli.failed = map[string]bool{"/dev/nvme1": true}
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, []map[string]any{nvme0, unreadRow(nvme1, "unreadable")}, rows(),
		"one unreadable controller")

	cli.failed = map[string]bool{"/dev/nvme0": true, "/dev/nvme1": true}
	listStart := time.Now().Truncate(time.Second)
	require.Error(t, collectCycle(t.Context(), c))
	assert.Equal(t, []map[string]any{unreadRow(nvme0, "unreadable"), unreadRow(nvme1, "unreadable")}, rows(),
		"a failed collection is published")
	lastList := listedAt()
	assert.WithinRange(t, lastList, listStart, time.Now(), "the read failure of the previous collection relisted")

	// The read failures make the next collection list the controllers again.
	cli.listErr = assert.AnError
	require.Error(t, collectCycle(t.Context(), c))
	assert.Equal(t, []map[string]any{unreadRow(nvme0, "not read"), unreadRow(nvme1, "not read")}, rows(),
		"a failed list keeps the known controllers")
	assert.Equal(t, lastList, listedAt(), "a failed list keeps the last list time")

	cli.listErr, cli.failed = nil, nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, []map[string]any{nvme0, nvme1}, rows(), "recovered")

	cli.failed = map[string]bool{"/dev/nvme1": true}
	require.NoError(t, collectCycle(t.Context(), c))
	cli.failed = nil
	cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1","ModelNumber":"Renamed model",
		"SerialNumber":"XXX00YYY","Firmware":"SU6SM009","PhysicalSize":4000787030016}]}`)
	require.NoError(t, collectCycle(t.Context(), c))
	updated := maps.Clone(nvme0)
	updated["Firmware"] = "SU6SM009"
	assert.Equal(t, []map[string]any{updated}, rows(),
		"a controller no longer listed is removed; a listed one keeps its chart model and refreshes its firmware")
}

func TestFunction_CanceledCollectionKeepsSnapshot(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	require.NoError(t, collectCycle(t.Context(), c))
	before := c.funcRouter.Handle(t.Context(), devicesMethod, nil)

	ctx, cancel := context.WithCancel(t.Context())
	cli.failed = map[string]bool{"/dev/nvme0": true, "/dev/nvme1": true}
	cli.onRead = cancel
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)

	assert.Equal(t, before, c.funcRouter.Handle(t.Context(), devicesMethod, nil))
}

func TestFunction_ConcurrentRequests(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.11", "nvme-smart-log.json")
	require.NoError(t, collectCycle(t.Context(), c))

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				// Status only: require must not run outside the test goroutine.
				assert.Equal(t, 200, c.funcRouter.Handle(t.Context(), devicesMethod, nil).Status)
			}
		}
	})
	for i := range 50 {
		// Alternate read failures so rows change between collections.
		cli.failed = map[string]bool{"/dev/nvme1": i%2 == 0}
		_ = collectCycle(t.Context(), c)
	}
	close(done)
	wg.Wait()
}

func TestFunction_Availability(t *testing.T) {
	c, _ := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	assert.Equal(t, 503, c.funcRouter.Handle(t.Context(), devicesMethod, nil).Status, "before the first collection")

	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, 503, c.funcRouter.Handle(t.Context(), devicesMethod, nil).Status, "a check publishes nothing")

	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 200, c.funcRouter.Handle(t.Context(), devicesMethod, nil).Status)

	assert.Equal(t, 404, c.funcRouter.Handle(t.Context(), "unknown", nil).Status)
	_, err := c.funcRouter.MethodParams(t.Context(), "unknown")
	assert.Error(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, 499, c.funcRouter.Handle(canceled, devicesMethod, nil).Status)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 503, c.funcRouter.Handle(t.Context(), devicesMethod, nil).Status, "after cleanup")
}

// devicesRows validates a response against the Function UI schema and returns
// its rows keyed by column name.
func devicesRows(t *testing.T, response *funcapi.FunctionResponse) []map[string]any {
	t.Helper()
	require.Equal(t, 200, response.Status, response.Message)
	validateTableSchema(t, response)
	assert.Equal(t, "Device", response.DefaultSortColumn)

	var rows []map[string]any
	for _, data := range response.Data.([][]any) {
		require.Len(t, data, len(response.Columns))
		row := make(map[string]any, len(data))
		for name, column := range response.Columns {
			row[name] = data[column.(map[string]any)["index"].(int)]
		}
		rows = append(rows, row)
	}
	return rows
}

func validateTableSchema(t *testing.T, response *funcapi.FunctionResponse) {
	t.Helper()
	raw, err := os.ReadFile("../../../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	var schemaDocument any
	require.NoError(t, json.Unmarshal(raw, &schemaDocument))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("function.json", schemaDocument))
	schema, err := compiler.Compile("function.json")
	require.NoError(t, err)
	// Match the standard envelope owned by jobmgr/functions.methodGeneration.
	wire, err := json.Marshal(map[string]any{
		"status":              response.Status,
		"type":                "table",
		"has_history":         false,
		"columns":             response.Columns,
		"data":                response.Data,
		"help":                response.Help,
		"default_sort_column": response.DefaultSortColumn,
	})
	require.NoError(t, err)
	var document any
	require.NoError(t, json.Unmarshal(wire, &document))
	require.NoError(t, schema.Validate(document))
}
