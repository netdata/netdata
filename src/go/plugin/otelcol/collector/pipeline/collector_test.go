// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

func TestJobSelectsProvisionedPipeline(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for _, root := range []string{first, second} {
		require.NoError(t, os.Mkdir(filepath.Join(root, "pipelines"), 0750))
	}
	outside := filepath.Join(first, "elsewhere.yaml")
	require.NoError(t, os.WriteFile(outside, []byte("service: {}"), 0600))
	registry := collectorapi.Registry{}
	Register(registry, "netdata-otelcol", multipath.New(first, second))
	creator, ok := registry.Lookup("pipeline")
	require.True(t, ok)
	c := creator.CreateV2().(*Collector)
	for _, name := range []string{"", outside, "../elsewhere.yaml", "https://example.com/input.yaml", "missing.yaml", "anything.conf"} {
		c.ConfigFile = name
		require.Error(t, c.Init(context.Background()), "%q", name)
	}
	c.ConfigFile = "pipeline.yaml"
	path := filepath.Join(second, "pipelines", c.ConfigFile)
	require.NoError(t, os.Mkdir(path, 0750))
	require.ErrorContains(t, c.Init(context.Background()), "regular file")
	path = filepath.Join(first, "pipelines", c.ConfigFile)
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.NoError(t, c.Init(context.Background()))
	require.Equal(t, path, c.path)
}
