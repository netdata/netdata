// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

func validSample(v uint64) sample {
	return sample{
		value: v,
		valid: true,
	}
}

func TestReadMemory(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		want       observations
		wantUsable bool
	}{
		"WinRM text": {
			rows: fixtureRows(map[string]any{
				"TotalVisibleMemorySize": "4",
				"FreePhysicalMemory":     "1",
				"TotalVirtualMemorySize": "6",
				"FreeVirtualMemory":      "2",
			}),
			want: observations{
				memoryFree: validSample(1024),
				memoryUsed: validSample(3072),
				swapFree:   validSample(2048),
				swapUsed:   validSample(4096),
			},
			wantUsable: true,
		},
		"swap alone": {
			rows: fixtureRows(map[string]any{
				"TotalVirtualMemorySize": uint64(6),
				"FreeVirtualMemory":      uint64(2),
			}),
			want: observations{
				swapFree: validSample(2048),
				swapUsed: validSample(4096),
			},
			wantUsable: true,
		},
		"more available commit than the limit leaves the commit charge out": {
			rows: fixtureRows(map[string]any{
				"TotalVirtualMemorySize": uint64(2),
				"FreeVirtualMemory":      uint64(6),
			}),
			want: observations{
				swapFree: validSample(6144),
			},
			wantUsable: true,
		},
		"more than one instance": {
			rows: fixtureRows(map[string]any{"FreePhysicalMemory": uint64(1)}, map[string]any{"FreePhysicalMemory": uint64(1)}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readMemory(tc.rows.rows))
			assert.Equal(t, tc.want, o)
		})
	}
}

// memoryCounterValues places values by WMI property where readMemoryCounters
// stores them.
func memoryCounterValues(values map[string]sample) [len(memoryCounters)]sample {
	var samples [len(memoryCounters)]sample
	for property, value := range values {
		i := slices.IndexFunc(memoryCounters[:], func(c rawCounter) bool { return c.property == property })
		samples[i] = value
	}
	return samples
}

func TestReadMemoryCounters(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		want       observations
		wantUsable bool
	}{
		"WinRM text, a malformed value and more pages than faults": {
			rows: fixtureRows(map[string]any{
				"AvailableBytes":   "6596587520",
				"CommittedBytes":   "malformed",
				"PageFaultsPersec": "100",
				"PagesPersec":      "120",
			}),
			want: observations{
				memoryCounters: memoryCounterValues(map[string]sample{"AvailableBytes": validSample(6596587520)}),
				pageFaults: pageFaults{
					minor: validSample(0),
					major: validSample(120),
				},
			},
			wantUsable: true,
		},
		"page faults need both counters": {
			rows: fixtureRows(map[string]any{
				"PageFaultsPersec":     uint32(100),
				"SystemCodeTotalBytes": uint64(0),
			}),
			want: observations{
				memoryCounters: memoryCounterValues(map[string]sample{"SystemCodeTotalBytes": validSample(0)}),
			},
			wantUsable: true,
		},
		"page faults alone": {
			rows: fixtureRows(map[string]any{
				"PageFaultsPersec": uint32(100),
				"PagesPersec":      uint32(30),
			}),
			want: observations{
				pageFaults: pageFaults{
					minor: validSample(70),
					major: validSample(30),
				},
			},
			wantUsable: true,
		},
		"no counter": {
			rows: fixtureRows(map[string]any{"PageFaultsPersec": uint32(100)}),
		},
		"more than one instance": {
			rows: fixtureRows(memoryCountersRow(), memoryCountersRow()),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readMemoryCounters(tc.rows.rows))
			assert.Equal(t, tc.want, o)
		})
	}
}

func TestReadNUMANodes(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		want       []numaNode
		wantUsable bool
	}{
		"nodes; the total is not a node": {
			rows: fixtureRows(
				map[string]any{"Name": "0", "FreeAndZeroPageListMBytes": uint32(4304), "StandbyListMBytes": uint32(0)},
				map[string]any{"Name": "1", "FreeAndZeroPageListMBytes": "malformed", "StandbyListMBytes": "6598"},
				map[string]any{"Name": "_Total", "FreeAndZeroPageListMBytes": uint32(4304), "StandbyListMBytes": uint32(6598)},
			),
			want: []numaNode{
				{
					name:    "0",
					free:    validSample(4304),
					standby: validSample(0),
				},
				{
					name:    "1",
					standby: validSample(6598),
				},
			},
			wantUsable: true,
		},
		"no node reports a value": {
			rows: fixtureRows(map[string]any{"Name": "0"}, map[string]any{"FreeAndZeroPageListMBytes": uint32(1)}),
		},
		"a host without NUMA nodes": {
			wantUsable: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readNUMANodes(tc.rows.rows))
			assert.Equal(t, tc.want, o.numaNodes)
		})
	}
}

func TestReadPagingFiles(t *testing.T) {
	pagingFileRow := func(name string, used, size any) map[string]any {
		return map[string]any{"Name": name, "PercentUsage": used, "PercentUsage_Base": size}
	}
	file := func(path string, usedPages, freePages uint64) pagingFile {
		return pagingFile{
			path: path,
			used: validSample(usedPages * 4096),
			free: validSample(freePages * 4096),
		}
	}
	for name, tc := range map[string]struct {
		rows       queryResult
		want       []pagingFile
		wantUsable bool
	}{
		"names with and without the NT prefix; the total is not a file": {
			rows: fixtureRows(
				pagingFileRow(`\??\C:\pagefile.sys`, uint32(10), uint32(100)),
				pagingFileRow(`D:\pagefile.sys`, "0", "50"),
				pagingFileRow("_Total", uint32(10), uint32(150)),
			),
			want:       []pagingFile{file(`C:\pagefile.sys`, 10, 90), file(`D:\pagefile.sys`, 0, 50)},
			wantUsable: true,
		},
		"a duplicated path keeps its first valid sample": {
			rows: fixtureRows(
				pagingFileRow(`\??\C:\pagefile.sys`, uint32(10), uint32(0)),
				pagingFileRow(`C:\pagefile.sys`, uint32(20), uint32(100)),
				pagingFileRow(`\??\C:\pagefile.sys`, uint32(30), uint32(100)),
			),
			want:       []pagingFile{file(`C:\pagefile.sys`, 20, 80)},
			wantUsable: true,
		},
		"inconsistent samples leave gaps": {
			rows: fixtureRows(
				pagingFileRow(`C:\pagefile.sys`, uint32(101), uint32(100)),
				pagingFileRow(`D:\pagefile.sys`, nil, uint32(100)),
				pagingFileRow(`E:\pagefile.sys`, uint32(0), uint64(math.MaxUint64/4096+1)),
				pagingFileRow(`F:\pagefile.sys`, uint32(100), uint32(100)),
				pagingFileRow(`\??\`, uint32(1), uint32(100)),
			),
			want:       []pagingFile{file(`F:\pagefile.sys`, 100, 0)},
			wantUsable: true,
		},
		"no file gives a sample": {
			rows: fixtureRows(pagingFileRow(`C:\pagefile.sys`, uint32(1), uint32(0))),
		},
		"a host without paging files": {
			rows:       fixtureRows(pagingFileRow("_Total", uint32(0), uint32(0))),
			wantUsable: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readPagingFiles(tc.rows.rows))
			assert.Equal(t, tc.want, o.pagingFiles)
		})
	}
}

// TestCollector_MemoryCountersFeedNativeDimensions checks that each WMI value
// reaches the native chart dimension that reads it: the Memory counters as
// src/collectors/windows.plugin/perflib-memory.c reads them (minor page faults
// are all faults less Pages/sec), the commit limit and available commit as
// GetSystemRAM.c charts the swap, each paging file's pages, in 4 KiB pages,
// as perflib-pagefile.c charts them, and each NUMA node's MiB as
// perflib-numa.c sends them.
func TestCollector_MemoryCountersFeedNativeDimensions(t *testing.T) {
	native := map[string]nativeDimension{
		"AvailableBytes":                  {"mem.available", "avail"},
		"PageReadsPersec":                 {"mem.swap_iops", "read"},
		"PageWritesPersec":                {"mem.swap_iops", "write"},
		"PagesInputPersec":                {"mem.swapio", "in"},
		"PagesOutputPersec":               {"mem.swapio", "out"},
		"CommittedBytes":                  {"mem.committed", "committed"},
		"CommitLimit":                     {"mem.committed", "limit"},
		"CacheBytes":                      {"mem.system_cache", "cache"},
		"CacheBytesPeak":                  {"mem.system_cache", "peak"},
		"SystemCacheResidentBytes":        {"mem.system_cache", "resident"},
		"FreeAndZeroPageListBytes":        {"mem.page_lists", "free"},
		"ModifiedPageListBytes":           {"mem.page_lists", "modified"},
		"StandbyCacheCoreBytes":           {"mem.page_lists", "standby_core"},
		"StandbyCacheNormalPriorityBytes": {"mem.page_lists", "standby_normal"},
		"StandbyCacheReserveBytes":        {"mem.page_lists", "standby_reserve"},
		"PoolPagedBytes":                  {"mem.system_pool_size", "paged"},
		"PoolNonpagedBytes":               {"mem.system_pool_size", "non-paged"},
		"PoolPagedResidentBytes":          {"mem.system_pool_paged", "resident"},
		"PoolPagedAllocs":                 {"mem.system_pool_allocs", "paged"},
		"PoolNonpagedAllocs":              {"mem.system_pool_allocs", "non-paged"},
		"FreeSystemPageTableEntries":      {"mem.system_page_table_entries", "free"},
		"SystemCodeResidentBytes":         {"mem.system_code", "resident"},
		"SystemCodeTotalBytes":            {"mem.system_code", "total"},
		"SystemDriverResidentBytes":       {"mem.system_drivers", "resident"},
		"SystemDriverTotalBytes":          {"mem.system_drivers", "total"},
		"CacheFaultsPersec":               {"mem.page_faults_breakdown", "cache"},
		"DemandZeroFaultsPersec":          {"mem.page_faults_breakdown", "demand_zero"},
		"TransitionFaultsPersec":          {"mem.page_faults_breakdown", "transition"},
		"WriteCopiesPersec":               {"mem.page_faults_breakdown", "write_copies"},
		"TransitionPagesRePurposedPersec": {"mem.transition_repurposed", "repurposed"},
	}
	number := func(value any) float64 {
		switch v := value.(type) {
		case uint32:
			return float64(v)
		case uint64:
			return float64(v)
		case string:
			n, err := strconv.ParseUint(v, 10, 64)
			require.NoError(t, err)
			return float64(n)
		}
		t.Fatalf("unexpected fixture value %v", value)
		return 0
	}

	// Values by the native pagefile or node label, empty for the host's charts.
	want := map[string]map[nativeDimension]float64{"": {}}
	counters := memoryCountersRow()
	for property, dimension := range native {
		want[""][dimension] = number(counters[property])
	}
	faults, pages := number(counters["PageFaultsPersec"]), number(counters["PagesPersec"])
	want[""][nativeDimension{"mem.pgfaults", "minor"}] = faults - pages
	want[""][nativeDimension{"mem.pgfaults", "major"}] = pages
	results := validQueryResults()
	osMemory := results[queryMemory].rows[0]
	commitLimit, commitAvailable := number(osMemory["totalvirtualmemorysize"]), number(osMemory["freevirtualmemory"])
	want[""][nativeDimension{"mem.swap", "free"}] = commitAvailable * 1024
	want[""][nativeDimension{"mem.swap", "used"}] = (commitLimit - commitAvailable) * 1024
	for _, row := range results[queryPagingFiles].rows {
		name := row["name"].(string)
		if name == "_Total" {
			continue
		}
		path := strings.ReplaceAll(strings.TrimPrefix(name, `\??\`), `\`, "/")
		used, size := number(row["percentusage"]), number(row["percentusage_base"])
		want[path] = map[nativeDimension]float64{
			{"mem.pagefile_usage", "used"}: used * 4096,
			{"mem.pagefile_usage", "free"}: (size - used) * 4096,
		}
	}

	for _, row := range results[queryNUMANodes].rows {
		node := row["name"].(string)
		if node == "_Total" {
			continue
		}
		want[node] = map[nativeDimension]float64{
			{"mem.numa_node_mem_usage", "free"}:    number(row["freeandzeropagelistmbytes"]),
			{"mem.numa_node_mem_usage", "standby"}: number(row["standbylistmbytes"]),
		}
	}

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: timedQueryResults(),
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		samples := parseSamples(t, output)

		got := make(map[string]map[nativeDimension]float64)
		for id, chart := range parseCharts(t, output) {
			if !strings.HasPrefix(chart.context, "mem.") {
				continue
			}
			instance := chart.labels["pagefile"] + chart.labels["node"]
			if got[instance] == nil {
				got[instance] = make(map[nativeDimension]float64)
			}
			for dimension, value := range samples[id] {
				got[instance][nativeDimension{chart.context, dimension}] = value
			}
		}
		assert.Equal(t, want, got)
	})
}
