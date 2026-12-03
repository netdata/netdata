// SPDX-License-Identifier: GPL-3.0-or-later

package mdflush

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/mdflush"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("mdflush")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote\n"), c), "collects only from the local host")
	c.requireSupport = func() error { return errors.New("missing BTF") }
	require.ErrorContains(t, c.Run(t.Context(), func() { t.Fatal("job became ready") }), "missing BTF")
}

type counts struct {
	values    map[probe.Device]uint64
	afterRead func(probe.Device)
	closed    bool
}

func (r *counts) Count(id probe.Device) (uint64, error) {
	total := r.values[id]
	r.values[id] = total
	if r.afterRead != nil {
		r.afterRead(id)
	}
	return total, nil
}

func (r *counts) Forget(id probe.Device) error {
	delete(r.values, id)
	return nil
}

func (r *counts) Close() { r.closed = true }

func addArray(t *testing.T, root, name, number string) {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "md"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dev"), []byte(number+"\n"), 0600))
}

func TestArrayLifetimes(t *testing.T) {
	var readers []*counts
	i := inventory{
		path: t.TempDir(),
		open: func() (probe.Reader, error) {
			r := &counts{values: make(map[probe.Device]uint64)}
			readers = append(readers, r)
			return r, nil
		},
	}
	t.Cleanup(i.close)
	sample := func(want map[string]uint64) {
		t.Helper()
		got, err := i.sample(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, byArrayName(got))
	}
	sample(nil)
	require.Empty(t, readers)
	addArray(t, i.path, "md27", "9:27")
	addArray(t, i.path, "md_d27", "253:1728")
	// Disks whose name happens to start with md must also have the MD attribute group.
	require.NoError(t, os.Mkdir(filepath.Join(i.path, "mdfake"), 0700))
	sample(map[string]uint64{"md27": 0, "md_d27": 0})
	require.Len(t, readers, 1)
	first := readers[0]
	classic := probe.Device{Major: 9, Minor: 27}
	partitionable := probe.Device{Major: 253, Minor: 1728}
	first.values[classic] += 13
	first.values[partitionable] += 17
	sample(map[string]uint64{"md27": 13, "md_d27": 17})

	// The disk and its device number can be recycled between discovery and the map read.
	first.afterRead = func(id probe.Device) {
		if id == classic {
			require.NoError(t, os.Rename(filepath.Join(i.path, "md27"), filepath.Join(i.path, "retired")))
			addArray(t, i.path, "md27", "9:27")
			first.values[id] += 9
		}
	}
	sample(map[string]uint64{"md_d27": 17})
	first.afterRead = nil
	sample(map[string]uint64{"md27": 0, "md_d27": 17})
	first.values[classic] += 3
	sample(map[string]uint64{"md27": 3, "md_d27": 17})
	require.NoError(t, os.Rename(filepath.Join(i.path, "md27"), filepath.Join(i.path, "retired-again")))
	sample(map[string]uint64{"md_d27": 17})
	assert.NotContains(t, first.values, classic)

	// If all arrays were replaced between samples, the old module may have unloaded.
	require.NoError(t, os.Rename(filepath.Join(i.path, "md_d27"), filepath.Join(i.path, "retired-partitionable")))
	addArray(t, i.path, "md_work", "9:512")
	sample(map[string]uint64{"md_work": 0})
	assert.True(t, first.closed)
	require.Len(t, readers, 2)
	require.NoError(t, os.Rename(filepath.Join(i.path, "md_work"), filepath.Join(i.path, "retired-named")))
	sample(nil)
	assert.True(t, readers[1].closed)
}

func TestIncompleteInventory(t *testing.T) {
	reader := &counts{values: make(map[probe.Device]uint64)}
	i := inventory{path: t.TempDir(), open: func() (probe.Reader, error) { return reader, nil }}
	t.Cleanup(i.close)
	addArray(t, i.path, "md0", "9:0")
	_, err := i.sample(t.Context())
	require.NoError(t, err)
	addArray(t, i.path, "md1", "invalid")
	got, err := i.sample(t.Context())
	require.ErrorContains(t, err, "invalid device number")
	assert.Nil(t, got)
	assert.False(t, reader.closed)
	require.NoError(t, os.WriteFile(filepath.Join(i.path, "md1", "dev"), []byte("9:1\n"), 0600))
	reader.values[probe.Device{Major: 9}] += 15
	got, err = i.sample(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"md0": 15, "md1": 0}, byArrayName(got))
}

func TestNamedArrayChartIdentity(t *testing.T) {
	c := newCollector()
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	c.arrays.path = t.TempDir()
	c.arrays.open = func() (probe.Reader, error) { return &counts{values: make(map[probe.Device]uint64)}, nil }
	addArray(t, c.arrays.path, "md_work.data", "9:512")
	addArray(t, c.arrays.path, "md_work_data", "9:513")
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read())
	require.NoError(t, err)
	var names []string
	for _, action := range attempt.Plan().Actions {
		if chart, ok := action.(chartengine.CreateChartAction); ok {
			names = append(names, chart.Labels["device"])
		}
	}
	assert.ElementsMatch(t, []string{"md_work.data", "md_work_data"}, names)
}

func byArrayName(sample []arraySample) map[string]uint64 {
	if len(sample) == 0 {
		return nil
	}
	values := make(map[string]uint64, len(sample))
	for _, a := range sample {
		values[a.name] = a.count
	}
	return values
}

func TestDeviceNumberHandoffDuringDiscovery(t *testing.T) {
	reader := &counts{values: make(map[probe.Device]uint64)}
	i := inventory{path: t.TempDir(), open: func() (probe.Reader, error) { return reader, nil }}
	t.Cleanup(i.close)
	addArray(t, i.path, "md_a", "9:512")
	addArray(t, i.path, "md_peer", "9:600")
	_, err := i.sample(t.Context())
	require.NoError(t, err)
	id := probe.Device{Major: 9, Minor: 512}
	reader.values[id] = 12

	// One directory walk can open A before removal and B after B reuses A's number.
	addArray(t, i.path, "md_b", "9:512")
	_, overlapErr := i.sample(t.Context())
	require.NoError(t, os.Rename(filepath.Join(i.path, "md_a"), filepath.Join(i.path, "retired-a")))
	got, err := i.sample(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"md_b": 0, "md_peer": 0}, byArrayName(got))
	reader.values[id] += 5
	got, err = i.sample(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"md_b": 5, "md_peer": 0}, byArrayName(got))
	assert.ErrorContains(t, overlapErr, "9:512")
}

func TestModuleReplacementDuringDiscovery(t *testing.T) {
	var readers []*counts
	i := inventory{path: t.TempDir(), open: func() (probe.Reader, error) {
		r := &counts{values: make(map[probe.Device]uint64)}
		readers = append(readers, r)
		return r, nil
	}}
	t.Cleanup(i.close)
	addArray(t, i.path, "md0", "9:0")
	_, err := i.sample(t.Context())
	require.NoError(t, err)
	first := readers[0]
	addArray(t, i.path, "md1", "9:1")
	// The driver can unload after discovery saw its last old disk and reload
	// before the same walk discovers a disk served by its replacement.
	first.afterRead = func(id probe.Device) {
		if id == (probe.Device{Major: 9}) {
			require.NoError(t, os.Rename(filepath.Join(i.path, "md0"), filepath.Join(i.path, "retired")))
		}
	}
	_, err = i.sample(t.Context())
	require.ErrorContains(t, err, "disappeared")
	_, err = i.sample(t.Context())
	require.NoError(t, err)
	assert.True(t, first.closed)
	require.Len(t, readers, 2, "the only remaining array must use the current driver")
	readers[1].values[probe.Device{Major: 9, Minor: 1}] += 4
	got, err := i.sample(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"md1": 4}, byArrayName(got))
}
