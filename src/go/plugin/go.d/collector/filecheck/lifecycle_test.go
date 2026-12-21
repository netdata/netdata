// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"math"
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

func TestCollector_PathLifecycle(t *testing.T) {
	for name, glob := range map[string]bool{"literal": false, "glob": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "selected")
			file := filepath.Join(dir, "file")
			require.NoError(t, os.Mkdir(dir, 0700))
			require.NoError(t, os.WriteFile(file, []byte("content"), 0600))

			c := New()
			now := time.Now()
			c.now = func() time.Time { return now }
			c.Files.Include = []string{file}
			c.Dirs.Include = []string{dir}
			c.Dirs.CollectDirSize = true
			if glob {
				c.Files.Include = []string{filepath.Join(dir, "*")}
				c.Dirs.Include = []string{filepath.Join(root, "sel*")}
			}
			poll := newPoller(t, c)
			initial := createdIDs(poll())
			require.NotEmpty(t, initial)
			original := c.ChartTemplateSet()
			now = now.Add(time.Minute + time.Second)
			assert.Empty(t, createdIDs(poll()))
			require.Same(t, original, c.ChartTemplateSet())

			// A missing path stays selected until the next scan. Only the existence
			// charts survive a failed stat, even between discovery passes.
			moved := filepath.Join(root, "moved")
			require.NoError(t, os.Rename(dir, moved))
			absent := poll()
			status := updatedIDs(absent)
			readings := removedIDs(absent)
			require.NotEmpty(t, status)
			require.NotEmpty(t, readings)
			assert.ElementsMatch(t, initial, append(status, readings...))
			assert.Equal(t, map[string]map[string]float64{
				"file:" + file: {"exist": 0, "not_exist": 1},
				"dir:" + dir:   {"exist": 0, "not_exist": 1},
			}, observations(t, c))

			now = now.Add(time.Minute + time.Second)
			scan := poll()
			if glob {
				assert.ElementsMatch(t, status, removedIDs(scan))
				assert.Empty(t, observations(t, c))
				assert.Empty(t, c.ChartTemplateSet().Entries())
			} else {
				assert.Empty(t, removedIDs(scan))
				assert.ElementsMatch(t, status, updatedIDs(scan))
			}
			for range 12 {
				assert.Empty(t, removedIDs(poll()))
			}

			require.NoError(t, os.Rename(moved, dir))
			if glob {
				assert.Empty(t, updatedIDs(poll()))
				now = now.Add(time.Minute + time.Second)
			}
			recovery := poll()
			assert.ElementsMatch(t, initial, updatedIDs(recovery))
			if glob {
				assert.ElementsMatch(t, initial, createdIDs(recovery))
			} else {
				assert.ElementsMatch(t, readings, createdIDs(recovery))
			}
			assert.Equal(t, float64(len("content")), observations(t, c)["dir:"+dir]["size_bytes"])
		})
	}
}

func TestCollector_PathIdentity(t *testing.T) {
	root := t.TempDir()
	c := New()
	now := time.Now()
	c.now = func() time.Time { return now }
	var files []string
	for i, base := range []string{"app.log", "app_log", "app log"} {
		path := filepath.Join(root, base)
		require.NoError(t, os.WriteFile(path, make([]byte, i+1), 0600))
		files = append(files, path)
	}
	// A long literal still needs an existence chart and must not break publication for its peers.
	longPath := filepath.Join(root, strings.Repeat("x", 1300))
	c.Files.Include = []string{filepath.Join(root, "app*"), longPath}
	poll := newPoller(t, c)
	plan := poll()
	_, err := chartemit.InspectPlan(plan, chartemit.EmitEnv{TypeID: "filecheck_test"})
	require.NoError(t, err)
	byPath := make(map[string][]string)
	ids := make(map[string][]string)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			path := create.Labels["file_path"]
			ids[path] = append(ids[path], create.ChartID)
			assert.Equal(t, map[string]string{"file_path": path}, create.Labels)
			byPath[path] = append(byPath[path], create.Meta.Context)
		}
	}
	require.NotEmpty(t, byPath[longPath])
	reference := byPath[files[0]]
	require.NotEmpty(t, reference)
	got := observations(t, c)
	for i, path := range files {
		assert.ElementsMatch(t, reference, byPath[path])
		assert.Equal(t, float64(i+1), got["file:"+path]["size_bytes"])
	}

	// Removing one of the aliases must leave all of its peers untouched.
	require.NoError(t, os.Rename(files[0], filepath.Join(root, "moved")))
	now = now.Add(time.Minute + time.Second)
	changed := poll()
	assert.ElementsMatch(t, ids[files[0]], removedIDs(changed))
	assert.Empty(t, createdIDs(changed))
	kept := append(ids[files[1]], ids[files[2]]...)
	assert.ElementsMatch(t, append(kept, ids[longPath]...), updatedIDs(changed))
}

func TestCollector_WrongType(t *testing.T) {
	c := New()
	c.Files.Include = []string{"testdata/dir"}
	c.Dirs.Include = []string{"testdata/file.log"}
	c.Dirs.CollectDirSize = true
	poll := newPoller(t, c)
	initial := poll()
	var gaps []string
	for _, action := range initial.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				if value.IsEmpty {
					gaps = append(gaps, update.ChartID)
				}
			}
		}
	}
	require.NotEmpty(t, gaps)
	for range 12 {
		plan := poll()
		assert.Empty(t, removedIDs(plan))
		assert.ElementsMatch(t, updatedIDs(initial), updatedIDs(plan))
	}
	for _, fields := range observations(t, c) {
		assert.Equal(t, 1.0, fields["exist"])
		for name, value := range fields {
			if name != "exist" && name != "not_exist" {
				assert.True(t, math.IsNaN(value), name)
			}
		}
	}
}

func TestCollector_UnreadableSubdirectory(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	require.NoError(t, os.Mkdir(child, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(child, "file"), []byte("hello"), 0600))

	c := New()
	c.Dirs.Include = []string{root}
	c.Dirs.CollectDirSize = true
	poll := newPoller(t, c)
	initial := poll()
	require.Equal(t, 5.0, observations(t, c)["dir:"+root]["size_bytes"])

	require.NoError(t, os.Chmod(child, 0000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(child, 0700)) })
	if _, err := os.ReadDir(child); err == nil {
		t.Skip("filesystem or process permissions allow reading a mode-000 directory")
	}
	partial := poll()
	assert.Empty(t, removedIDs(partial))
	assert.ElementsMatch(t, updatedIDs(initial), updatedIDs(partial))
	fields := observations(t, c)["dir:"+root]
	assert.Equal(t, 1.0, fields["files_count"])
	assert.True(t, math.IsNaN(fields["size_bytes"]))

	require.NoError(t, os.Chmod(child, 0700))
	assert.Empty(t, createdIDs(poll()))
	assert.Equal(t, 5.0, observations(t, c)["dir:"+root]["size_bytes"])
}

func createdIDs(plan chartengine.Plan) (ids []string) {
	for _, a := range plan.Actions {
		if v, ok := a.(chartengine.CreateChartAction); ok {
			ids = append(ids, v.ChartID)
		}
	}
	return ids
}

func removedIDs(plan chartengine.Plan) (ids []string) {
	for _, a := range plan.Actions {
		if v, ok := a.(chartengine.RemoveChartAction); ok {
			ids = append(ids, v.ChartID)
		}
	}
	return ids
}

func updatedIDs(plan chartengine.Plan) (ids []string) {
	for _, a := range plan.Actions {
		if v, ok := a.(chartengine.UpdateChartAction); ok {
			ids = append(ids, v.ChartID)
		}
	}
	return ids
}
