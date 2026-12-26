// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestJavaJobDefaultsAndChecks(t *testing.T) {
	runtime, _ := runtimeFixture(t)
	creator := Creator(runtime)
	stock, err := os.ReadFile("../../config/java/java.conf")
	require.NoError(t, err)
	require.NoError(t, creator.InputValidator.ValidateFile(stock))
	var file struct {
		Jobs []Config `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(stock, &file))
	off := Config{
		ExcludeUIDs: []uint32{},
	}
	require.Equal(t, []Config{off}, file.Jobs)
	require.Equal(t, &off, creator.Config())
	c := creator.CreateV2().(*Collector)
	require.Equal(t, off, c.Configuration())
	const live = `{"live_instrumentation":true,"exclude_uids":[10001,4294967294]}`
	require.NoError(t, creator.InputValidator.ValidateJob([]byte(live), "application/json"))
	require.NoError(t, json.Unmarshal([]byte(live), &c.Config))
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	require.NoDirExists(t, runtime.StateDir)
	require.False(t, c.allows(10001))
	require.True(t, c.allows(10002))
	c.ExcludeUIDs = []uint32{1, 1}
	require.Error(t, c.Init(t.Context()))
	require.Error(t, c.Check(t.Context()))
}
