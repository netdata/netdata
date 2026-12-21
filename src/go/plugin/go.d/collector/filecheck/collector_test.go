// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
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

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		files   filesConfig
		dirs    dirsConfig
		wantErr bool
	}{
		"no includes": {wantErr: true},
		"invalid file exclusion": {
			files: filesConfig{
				Include: []string{"file"},
				Exclude: []string{"["},
			},
			wantErr: true,
		},
		"invalid directory exclusion": {
			dirs: dirsConfig{
				Include: []string{"dir"},
				Exclude: []string{"["},
			},
			wantErr: true,
		},
		"missing file": {files: filesConfig{
			Include: []string{"missing"},
		}},
		"missing directory": {dirs: dirsConfig{
			Include: []string{"missing"},
		}},
		"empty glob": {files: filesConfig{
			Include: []string{"missing/*"},
		}},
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
	emptyFile := map[string]float64{
		"exist": 1, "not_exist": 0, "mtime_ago": ageAt(t, now, "testdata/empty_file.log"), "size_bytes": 0,
	}
	file := map[string]float64{
		"exist":      1,
		"not_exist":  0,
		"mtime_ago":  ageAt(t, now, "testdata/file.log"),
		"size_bytes": 5707,
	}
	dir := map[string]float64{"exist": 1, "not_exist": 0, "mtime_ago": ageAt(t, now, "testdata/dir"), "files_count": 3}
	missing := map[string]float64{"exist": 0, "not_exist": 1}

	for name, test := range map[string]struct {
		files filesConfig
		dirs  dirsConfig
		want  map[string]map[string]float64
	}{
		"listed paths and directory size": {
			files: filesConfig{
				Include: []string{"testdata/empty_file.log", "testdata/file.log", "testdata/missing"},
			},
			dirs: dirsConfig{
				Include:        []string{"testdata/dir", "testdata/missing"},
				CollectDirSize: true,
			},
			want: map[string]map[string]float64{
				"file:testdata/empty_file.log": emptyFile,
				"file:testdata/file.log":       file,
				"file:testdata/missing":        missing,
				"dir:testdata/missing":         missing,
				"dir:testdata/dir": {
					"exist": 1, "not_exist": 0, "mtime_ago": ageAt(t, now, "testdata/dir"), "files_count": 3, "size_bytes": 8160,
				},
			},
		},
		"overlapping patterns use native separators and select one kind of object": {
			files: filesConfig{
				Include: []string{"testdata/*log", "testdata/*.log", "testdata/*ir"},
			},
			dirs: dirsConfig{
				Include: []string{"testdata/*", "testdata/*ir"},
			},
			want: map[string]map[string]float64{
				"file:" + filepath.FromSlash("testdata/empty_file.log"): emptyFile,
				"file:" + filepath.FromSlash("testdata/file.log"):       file,
				"dir:" + filepath.FromSlash("testdata/dir"):             dir,
			},
		},
		"exclusions apply to pattern matches only": {
			files: filesConfig{
				Include: []string{"testdata/*.log", "testdata/file.log"},
				Exclude: []string{"*"},
			},
			dirs: dirsConfig{
				Include: []string{"testdata/*"},
				Exclude: []string{"*"},
			},
			want: map[string]map[string]float64{"file:testdata/file.log": file},
		},
		"missing files only": {
			files: filesConfig{
				Include: []string{"testdata/missing"},
			},
			want: map[string]map[string]float64{"file:testdata/missing": missing},
		},
		"missing directories only": {
			dirs: dirsConfig{
				Include: []string{"testdata/missing"},
			},
			want: map[string]map[string]float64{"dir:testdata/missing": missing},
		},
		"unmatched pattern": {
			files: filesConfig{
				Include: []string{"testdata/*.missing"},
			},
			want: map[string]map[string]float64{},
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

func TestCollector_CollectWrongObjectType(t *testing.T) {
	// A path listed without wildcards can turn out to be the other kind of object.
	c := New()
	c.Files.Include = []string{"testdata/dir"}
	c.Dirs.Include = []string{"testdata/file.log"}
	c.Dirs.CollectDirSize = true
	poll := newPoller(t, c)
	poll()

	assert.Equal(t, map[string]map[string]string{
		"file:testdata/dir": {
			"exist": "1", "not_exist": "0", "mtime_ago": "NaN", "size_bytes": "NaN",
		},
		"dir:testdata/file.log": {
			"exist": "1", "not_exist": "0", "mtime_ago": "NaN", "files_count": "NaN", "size_bytes": "NaN",
		},
	}, formatValues(observations(t, c)))
}

func TestCollector_CollectUnreadableSubdirectory(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(child, "file"), []byte("hello"), 0o600))

	c := New()
	now := time.Now()
	c.now = func() time.Time { return now }
	c.Dirs.Include = []string{root}
	c.Dirs.CollectDirSize = true
	poll := newPoller(t, c)
	want := func(size string) map[string]map[string]string {
		return map[string]map[string]string{
			"dir:" + root: {
				"exist":       "1",
				"not_exist":   "0",
				"mtime_ago":   fmt.Sprint(ageAt(t, now, root)),
				"files_count": "1",
				"size_bytes":  size,
			},
		}
	}
	poll()
	require.Equal(t, want("5"), formatValues(observations(t, c)))

	require.NoError(t, os.Chmod(child, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(child, 0o700)) })
	if _, err := os.ReadDir(child); err == nil {
		t.Skip("filesystem or process permissions allow reading a mode-000 directory")
	}
	poll()
	assert.Equal(t, want("NaN"), formatValues(observations(t, c)))

	require.NoError(t, os.Chmod(child, 0o700))
	poll()
	assert.Equal(t, want("5"), formatValues(observations(t, c)))
}

func TestCollector_CollectWarnings(t *testing.T) {
	// Each invalid pattern and each path that cannot be checked gets its own warning, and the other entries still
	// collect. A path whose stat fails for a reason other than not-found reports exist, without readings.
	locked := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	first, second := filepath.Join(locked, "first"), filepath.Join(locked, "second")
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
	if _, err := os.Stat(first); errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem or process permissions allow searching a mode-000 directory")
	}

	var logs bytes.Buffer
	c := New()
	c.Logger = logger.NewWithWriter(&logs)
	c.Files.Include = []string{"testdata/[", first, second, "testdata/file.log"}
	c.Dirs.Include = []string{"testdata/[x"}
	poll := newPoller(t, c)
	poll()

	got := observations(t, c)
	assert.Equal(t, map[string]float64{"exist": 1, "not_exist": 0}, got["file:"+first])
	assert.Equal(t, map[string]float64{"exist": 1, "not_exist": 0}, got["file:"+second])
	assert.Contains(t, got, "file:testdata/file.log")
	for _, want := range []string{
		"files.include: invalid pattern",
		"dirs.include: invalid pattern",
		"check path: stat " + first,
		"check path: stat " + second,
	} {
		assert.Contains(t, logs.String(), want)
	}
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

// newPoller initializes c and returns a function that runs one successful collection and returns its committed chart
// plan. It captures the job's native templates after each collection and keeps one planner across selection changes,
// as the job runtime does.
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
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{
			TemplateSet: set,
		})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}

// observations returns the stored values by "kind:path" and field, independently of the internal metric names.
func observations(t *testing.T, c *Collector) map[string]map[string]float64 {
	t.Helper()
	got := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		kind := fileKind
		path, ok := labels.Get("file_path")
		if !ok {
			kind = dirKind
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

// formatValues makes observations with gaps comparable: NaN, an unavailable reading, never equals itself.
func formatValues(observed map[string]map[string]float64) map[string]map[string]string {
	formatted := make(map[string]map[string]string, len(observed))
	for key, fields := range observed {
		formatted[key] = make(map[string]string, len(fields))
		for field, value := range fields {
			formatted[key][field] = fmt.Sprint(value)
		}
	}
	return formatted
}

// ageAt returns the whole seconds between the path's modification time and now.
func ageAt(t *testing.T, now time.Time, path string) float64 {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return float64(int64(now.Sub(fi.ModTime()).Seconds()))
}
