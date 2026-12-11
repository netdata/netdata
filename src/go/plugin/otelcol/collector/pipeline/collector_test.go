// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Init(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	put := func(path string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0750))
		require.NoError(t, os.WriteFile(path, []byte("service: {}"), 0600))
	}
	outside := filepath.Join(first, "outside.yaml")
	put(outside)
	put(filepath.Join(first, "pipelines", "both.yaml"))
	put(filepath.Join(second, "pipelines", "both.yaml"))
	put(filepath.Join(second, "pipelines", "second.yml"))
	require.NoError(t, os.MkdirAll(filepath.Join(second, "pipelines", "directory.yaml"), 0750))

	tests := map[string]struct {
		configFile string
		wantPath   string
		wantErr    string
	}{
		"first directory wins":    {configFile: "both.yaml", wantPath: filepath.Join(first, "pipelines", "both.yaml")},
		"later directory":         {configFile: "second.yml", wantPath: filepath.Join(second, "pipelines", "second.yml")},
		"empty":                   {configFile: "", wantErr: "YAML filename"},
		"absolute path":           {configFile: outside, wantErr: "YAML filename"},
		"parent directory":        {configFile: "../outside.yaml", wantErr: "YAML filename"},
		"subdirectory":            {configFile: "nested/both.yaml", wantErr: "YAML filename"},
		"URL":                     {configFile: "https://example.com/input.yaml", wantErr: "YAML filename"},
		"backslash":               {configFile: `nested\both.yaml`, wantErr: "YAML filename"},
		"line break":              {configFile: "both\n.yaml", wantErr: "YAML filename"},
		"other extension":         {configFile: "both.conf", wantErr: "must end in .yaml or .yml"},
		"missing file":            {configFile: "missing.yaml", wantErr: "missing.yaml"},
		"directory with the name": {configFile: "directory.yaml", wantErr: "regular file"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			registry := collectorapi.Registry{}
			Register(registry, "netdata-otelcol", multipath.New(first, second))
			creator, ok := registry.Lookup("pipeline")
			require.True(t, ok)
			collector := creator.CreateV2().(*Collector)
			collector.ConfigFile = test.configFile

			err := collector.Init(context.Background())

			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantPath, collector.path)
		})
	}
}
