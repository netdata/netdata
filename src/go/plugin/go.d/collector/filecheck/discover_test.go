// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

func TestCollector_MissingPath(t *testing.T) {
	for name, usePatterns := range map[string]bool{"listed paths": false, "pattern matches": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "selected")
			file := filepath.Join(dir, "file")
			require.NoError(t, os.Mkdir(dir, 0o700))
			require.NoError(t, os.WriteFile(file, []byte("content"), 0o600))

			c := New()
			now := time.Now()
			c.now = func() time.Time { return now }
			c.Files.Include = []string{file}
			c.Dirs.Include = []string{dir}
			c.Dirs.CollectDirSize = true
			if usePatterns {
				c.Files.Include = []string{filepath.Join(dir, "*")}
				c.Dirs.Include = []string{filepath.Join(root, "sel*")}
			}
			afterDiscoveryInterval := func() { now = now.Add(c.DiscoveryEvery.Duration() + time.Second) }
			present := func() map[string]map[string]float64 {
				return map[string]map[string]float64{
					"file:" + file: {"exist": 1, "not_exist": 0, "mtime_ago": ageAt(t, now, file), "size_bytes": 7},
					"dir:" + dir: {
						"exist": 1, "not_exist": 0, "mtime_ago": ageAt(t, now, dir), "files_count": 1, "size_bytes": 7,
					},
				}
			}
			missing := map[string]map[string]float64{
				"file:" + file: {"exist": 0, "not_exist": 1},
				"dir:" + dir:   {"exist": 0, "not_exist": 1},
			}

			poll := newPoller(t, c)
			poll()
			require.Equal(t, present(), observations(t, c))
			templates := c.ChartTemplateSet()
			afterDiscoveryInterval()
			poll()
			require.Same(t, templates, c.ChartTemplateSet(), "an unchanged selection keeps its template set")

			// Until the next discovery, both kinds of selection keep a path that is gone.
			moved := filepath.Join(root, "moved")
			require.NoError(t, os.Rename(dir, moved))
			poll()
			assert.Equal(t, missing, observations(t, c))

			// Discovery keeps a listed path and drops a pattern match.
			afterDiscoveryInterval()
			poll()
			if usePatterns {
				assert.Empty(t, observations(t, c))
				assert.Empty(t, c.ChartTemplateSet().Entries())
			} else {
				assert.Equal(t, missing, observations(t, c))
				assert.Same(t, templates, c.ChartTemplateSet())
			}

			// A listed path reports its readings as soon as it is back; a pattern match after the next discovery.
			require.NoError(t, os.Rename(moved, dir))
			if usePatterns {
				poll()
				assert.Empty(t, observations(t, c))
				afterDiscoveryInterval()
			}
			poll()
			assert.Equal(t, present(), observations(t, c))
		})
	}
}

func TestCollector_PathIdentity(t *testing.T) {
	// Paths that differ only in characters a chart ID cannot hold get charts of their own. So does a path longer than
	// a chart ID can be, without breaking the output of the others.
	root := t.TempDir()
	var files []string
	for i, base := range []string{"app.log", "app_log", "app log"} {
		path := filepath.Join(root, base)
		require.NoError(t, os.WriteFile(path, make([]byte, i+1), 0o600))
		files = append(files, path)
	}
	longPath := filepath.Join(root, strings.Repeat("x", 1300))

	c := New()
	c.Files.Include = []string{filepath.Join(root, "app*"), longPath}
	plan := newPoller(t, c)()
	_, err := chartemit.InspectPlan(plan, chartemit.EmitEnv{
		TypeID: "filecheck_test",
	})
	require.NoError(t, err)

	pathOfChart := make(map[string]string)
	contextsOfPath := make(map[string][]string)
	for _, action := range plan.Actions {
		create, ok := action.(chartengine.CreateChartAction)
		if !ok {
			continue
		}
		path := create.Labels["file_path"]
		assert.Equal(t, map[string]string{"file_path": path}, create.Labels)
		require.NotContains(t, pathOfChart, create.ChartID)
		pathOfChart[create.ChartID] = path
		contextsOfPath[path] = append(contextsOfPath[path], create.Meta.Context)
	}
	require.NotEmpty(t, contextsOfPath[longPath])
	require.NotEmpty(t, contextsOfPath[files[0]])
	observed := observations(t, c)
	for i, path := range files {
		assert.ElementsMatch(t, contextsOfPath[files[0]], contextsOfPath[path], path)
		assert.Equal(t, float64(i+1), observed["file:"+path]["size_bytes"], path)
	}
}
