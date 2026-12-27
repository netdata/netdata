// SPDX-License-Identifier: GPL-3.0-or-later

package file

import (
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	const (
		jobDef = 11
		cfgDef = 22
		modDef = 33
	)
	tests := map[string]struct {
		test func(t *testing.T, tmp *tmpDir)
	}{
		"static, default: +job +conf +module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {
						UpdateEvery:        modDef,
						AutoDetectionRetry: modDef,
						Priority:           modDef,
					},
				}
				cfg := staticConfig{
					Default: confgroup.Default{
						UpdateEvery:        cfgDef,
						AutoDetectionRetry: cfgDef,
						Priority:           cfgDef,
					},
					Jobs: []confgroup.Config{
						{
							"name":                "name",
							"update_every":        jobDef,
							"autodetection_retry": jobDef,
							"priority":            jobDef,
						},
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "module",
							"update_every":        jobDef,
							"autodetection_retry": jobDef,
							"priority":            jobDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"static, module ha default": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{"module": {}}
				filename := tmp.join("module.conf")
				tmp.writeString(filename, `
ha:
  enabled: yes
jobs:
  - name: inherits
  - name: own
    ha:
      name: own-unit
  - name: vnode
    vnode: router
`)

				group, err := parse(reg, filename)

				require.NoError(t, err)
				require.Len(t, group.Configs, 3)
				assert.Equal(t, map[any]any{"enabled": true}, group.Configs[0].HA())
				assert.Equal(t, map[any]any{"name": "own-unit"}, group.Configs[1].HA())
				assert.Nil(t, group.Configs[2].HA())
			},
		},
		"static, CRLF and LF give equal jobs": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{"module": {}}
				const content = "ha:\n  enabled: yes\n  group: dc1\njobs:\n  - name: core\n    address: 192.0.2.10:161\n"
				require.NoError(t, os.MkdirAll(tmp.join("lf"), 0o755))
				require.NoError(t, os.MkdirAll(tmp.join("crlf"), 0o755))
				lf := tmp.join("lf/module.conf")
				crlf := tmp.join("crlf/module.conf")
				tmp.writeString(lf, content)
				tmp.writeString(crlf, strings.ReplaceAll(content, "\n", "\r\n"))

				lfGroup, err := parse(reg, lf)
				require.NoError(t, err)
				crlfGroup, err := parse(reg, crlf)
				require.NoError(t, err)

				require.Len(t, lfGroup.Configs, 1)
				assert.Equal(t, map[any]any{"enabled": true, "group": "dc1"}, lfGroup.Configs[0].HA())
				assert.Equal(t, lfGroup.Configs, crlfGroup.Configs)
			},
		},
		"static, default: +job +conf +module (merge all)": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {
						Priority: modDef,
					},
				}
				cfg := staticConfig{
					Default: confgroup.Default{
						AutoDetectionRetry: cfgDef,
					},
					Jobs: []confgroup.Config{
						{
							"name":         "name",
							"update_every": jobDef,
						},
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "module",
							"update_every":        jobDef,
							"autodetection_retry": cfgDef,
							"priority":            modDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"static, default: -job +conf +module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {
						UpdateEvery:        modDef,
						AutoDetectionRetry: modDef,
						Priority:           modDef,
					},
				}
				cfg := staticConfig{
					Default: confgroup.Default{
						UpdateEvery:        cfgDef,
						AutoDetectionRetry: cfgDef,
						Priority:           cfgDef,
					},
					Jobs: []confgroup.Config{
						{
							"name": "name",
						},
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "module",
							"update_every":        cfgDef,
							"autodetection_retry": cfgDef,
							"priority":            cfgDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"static, default: -job -conf +module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {
						UpdateEvery:        modDef,
						AutoDetectionRetry: modDef,
						Priority:           modDef,
					},
				}
				cfg := staticConfig{
					Jobs: []confgroup.Config{
						{
							"name": "name",
						},
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "module",
							"autodetection_retry": modDef,
							"priority":            modDef,
							"update_every":        modDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"static, default: -job -conf -module (+global)": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {},
				}
				cfg := staticConfig{
					Jobs: []confgroup.Config{
						{
							"name": "name",
						},
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "module",
							"autodetection_retry": collectorapi.AutoDetectionRetry,
							"priority":            collectorapi.Priority,
							"update_every":        collectorapi.UpdateEvery,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"sd, default: +job +module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"sd_module": {
						UpdateEvery:        modDef,
						AutoDetectionRetry: modDef,
						Priority:           modDef,
					},
				}
				cfg := sdConfig{
					{
						"name":                "name",
						"module":              "sd_module",
						"update_every":        jobDef,
						"autodetection_retry": jobDef,
						"priority":            jobDef,
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"module":              "sd_module",
							"name":                "name",
							"update_every":        jobDef,
							"autodetection_retry": jobDef,
							"priority":            jobDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"sd, default: -job +module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"sd_module": {
						UpdateEvery:        modDef,
						AutoDetectionRetry: modDef,
						Priority:           modDef,
					},
				}
				cfg := sdConfig{
					{
						"name":   "name",
						"module": "sd_module",
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "sd_module",
							"update_every":        modDef,
							"autodetection_retry": modDef,
							"priority":            modDef,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"sd, default: -job -module (+global)": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"sd_module": {},
				}
				cfg := sdConfig{
					{
						"name":   "name",
						"module": "sd_module",
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source: filename,
					Configs: []confgroup.Config{
						{
							"name":                "name",
							"module":              "sd_module",
							"update_every":        collectorapi.UpdateEvery,
							"autodetection_retry": collectorapi.AutoDetectionRetry,
							"priority":            collectorapi.Priority,
						},
					},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"sd, job has no 'module' or 'module' is empty": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"sd_module": {},
				}
				cfg := sdConfig{
					{
						"name": "name",
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source:  filename,
					Configs: []confgroup.Config{},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"conf registry has no module": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"sd_module": {},
				}
				cfg := sdConfig{
					{
						"name":   "name",
						"module": "module",
					},
				}
				filename := tmp.join("module.conf")
				tmp.writeYAML(filename, cfg)

				expected := &confgroup.Group{
					Source:  filename,
					Configs: []confgroup.Config{},
				}

				group, err := parse(reg, filename)

				require.NoError(t, err)
				assert.Equal(t, expected, group)
			},
		},
		"empty file": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{
					"module": {},
				}

				filename := tmp.createFile("empty-*")
				group, err := parse(reg, filename)

				assert.Nil(t, group)
				require.NoError(t, err)
			},
		},
		"only comments, unknown empty format": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{}

				filename := tmp.createFile("unknown-empty-format-*")
				tmp.writeString(filename, "# a comment")
				group, err := parse(reg, filename)

				assert.Nil(t, group)
				assert.NoError(t, err)
			},
		},
		"unknown format": {
			test: func(t *testing.T, tmp *tmpDir) {
				reg := confgroup.Registry{}

				filename := tmp.createFile("unknown-format-*")
				tmp.writeYAML(filename, "unknown")
				group, err := parse(reg, filename)

				assert.Nil(t, group)
				assert.Error(t, err)
			},
		},
	}

	for name, scenario := range tests {
		t.Run(name, func(t *testing.T) {
			tmp := newTmpDir(t, "parse-file-*")
			defer tmp.cleanup()

			scenario.test(t, tmp)
		})
	}
}

type strictFileInput struct{}

func (strictFileInput) ValidateJob([]byte, string) error { return nil }
func (strictFileInput) ValidateFile(data []byte) error {
	if strings.Count(string(data), "name:") > 1 {
		return os.ErrInvalid
	}
	return nil
}

func TestCollectorFileValidationBeforeDecode(t *testing.T) {
	reg := confgroup.Registry{"module": {InputValidator: strictFileInput{}}}
	tmp := newTmpDir(t, "parse-raw-*")
	defer tmp.cleanup()
	file := tmp.join("module.conf")
	tmp.writeString(file, "jobs:\n  - name: one\n    name: two\n")
	_, err := parse(reg, file)
	require.ErrorIs(t, err, os.ErrInvalid)
	tmp.writeString(file, "jobs:\n  - name: one\n")
	group, err := parse(reg, file)
	require.NoError(t, err)
	require.Len(t, group.Configs, 1)
	require.Equal(t, "one", group.Configs[0].Name())
	other := tmp.join("other.conf")
	tmp.writeString(other, "- module: module\n  name: one\n")
	_, err = parse(reg, other)
	require.ErrorContains(t, err, "requires its own configuration file")
}
