// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, map[string][]string{
		"file_existence_status": existenceStates,
		"dir_existence_status":  existenceStates,
	})
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		files   filesConfig
		dirs    dirsConfig
		wantErr bool
	}{
		"no includes": {wantErr: true},
		"invalid file exclusion": {
			files:   filesConfig{Include: []string{"file"}, Exclude: []string{"["}},
			wantErr: true,
		},
		"invalid directory exclusion": {
			dirs:    dirsConfig{Include: []string{"dir"}, Exclude: []string{"["}},
			wantErr: true,
		},
		"missing file":      {files: filesConfig{Include: []string{"missing"}}},
		"missing directory": {dirs: dirsConfig{Include: []string{"missing"}}},
		"empty glob":        {files: filesConfig{Include: []string{"missing/*"}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Files = test.files
			c.Dirs = test.dirs
			err := c.Init(t.Context())
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NoError(t, c.Check(t.Context()))
				assert.Empty(t, c.ChartTemplateSet().Entries())
				assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	// The test clock is fixed, even across a second boundary during collection.
	now := time.Now().Add(2 * time.Minute)
	age := func(path string) float64 {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		return float64(int64(now.Sub(fi.ModTime()).Seconds()))
	}
	empty := map[string]float64{"exist": 1, "not_exist": 0, "mtime_ago": age("testdata/empty_file.log"), "size_bytes": 0}
	file := map[string]float64{"exist": 1, "not_exist": 0, "mtime_ago": age("testdata/file.log"), "size_bytes": 5707}
	dir := map[string]float64{"exist": 1, "not_exist": 0, "mtime_ago": age("testdata/dir"), "files_count": 3}
	missing := map[string]float64{"exist": 0, "not_exist": 1}
	for name, test := range map[string]struct {
		files filesConfig
		dirs  dirsConfig
		want  map[string]map[string]float64
	}{
		"literal paths and recursive size": {
			files: filesConfig{Include: []string{"testdata/empty_file.log", "testdata/file.log", "testdata/missing"}},
			dirs:  dirsConfig{Include: []string{"testdata/dir", "testdata/missing"}, CollectDirSize: true},
			want: map[string]map[string]float64{
				"file:testdata/empty_file.log": empty,
				"file:testdata/file.log":       file,
				"file:testdata/missing":        missing,
				"dir:testdata/missing":         missing,
				"dir:testdata/dir": {
					"exist": 1, "not_exist": 0, "mtime_ago": age("testdata/dir"), "files_count": 3, "size_bytes": 8160,
				},
			},
		},
		"overlapping globs use native separators and skip other object types": {
			files: filesConfig{Include: []string{"testdata/*log", "testdata/*.log", "testdata/*ir"}},
			dirs:  dirsConfig{Include: []string{"testdata/*", "testdata/*ir"}},
			want: map[string]map[string]float64{
				"file:" + filepath.FromSlash("testdata/empty_file.log"): empty,
				"file:" + filepath.FromSlash("testdata/file.log"):       file,
				"dir:" + filepath.FromSlash("testdata/dir"):             dir,
			},
		},
		"exclusions apply to glob matches only": {
			files: filesConfig{Include: []string{"testdata/*.log", "testdata/file.log"}, Exclude: []string{"*"}},
			dirs:  dirsConfig{Include: []string{"testdata/*"}, Exclude: []string{"*"}},
			want:  map[string]map[string]float64{"file:testdata/file.log": file},
		},
		"missing files only": {
			files: filesConfig{Include: []string{"testdata/missing"}},
			want:  map[string]map[string]float64{"file:testdata/missing": missing},
		},
		"missing directories only": {
			dirs: dirsConfig{Include: []string{"testdata/missing"}},
			want: map[string]map[string]float64{"dir:testdata/missing": missing},
		},
		"unmatched glob": {
			files: filesConfig{Include: []string{"testdata/*.missing"}},
			want:  map[string]map[string]float64{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Files, c.Dirs = test.files, test.dirs
			c.now = func() time.Time { return now }
			poll := newPoller(t, c)
			poll()
			assert.Equal(t, test.want, observations(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// Read by path and field, independently of the internal metric namespace.
func observations(t *testing.T, c *Collector) map[string]map[string]float64 {
	t.Helper()
	got := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		kind := "file"
		path, ok := labels.Get("file_path")
		if !ok {
			kind = "dir"
			path, ok = labels.Get("dir_path")
			require.True(t, ok)
		}
		field, ok := labels.Get(name)
		if !ok {
			field, ok = labels.Get("measure_field")
			require.True(t, ok)
		}
		key := kind + ":" + path
		if got[key] == nil {
			got[key] = map[string]float64{}
		}
		require.NotContains(t, got[key], field)
		got[key][field] = value
	})
	return got
}

func TestCollector_CollectCanceled(t *testing.T) {
	c := New()
	c.Files.Include = []string{"testdata/file.log"}
	require.NoError(t, c.Init(t.Context()))
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Empty(t, observations(t, c))
}

// Capture the job's native templates after each poll and keep the same planner
// across inventory changes, including empty successful collections.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	require.NoError(t, c.Check(t.Context()))
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		set, err := source.Capture()
		require.NoError(t, err)
		require.NoError(t, cycle.CommitCycleSuccess())
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{TemplateSet: set})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}
