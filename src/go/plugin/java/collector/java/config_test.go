// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestJavaJobDefaultsAndChecks(t *testing.T) {
	runtime, _ := runtimeFixture(t)
	creator := Creator(runtime)
	stock, err := os.ReadFile("../../config/java.conf")
	require.NoError(t, err)
	require.NoError(t, creator.InputValidator.ValidateFile(stock))
	var file struct {
		Jobs []Config `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(stock, &file))
	off := Config{ExcludeUIDs: []uint32{}}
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

func TestJavaJobRejectsAmbiguousInput(t *testing.T) {
	validator := Creator(RuntimeConfig{}).InputValidator
	for name, input := range map[string]string{
		"duplicate opt-in":     "live_instrumentation: false\nlive_instrumentation: true",
		"duplicate exclusions": "exclude_uids: [1001]\nexclude_uids: []",
		"ambiguous boolean":    "live_instrumentation: yes",
		"quoted boolean":       "live_instrumentation: 'true'",
		"null boolean":         "live_instrumentation:",
		"tagged boolean":       "live_instrumentation: !!bool true",
		"anchor":               "live_instrumentation: &a true",
		"alias":                "exclude_uids: [&id 1001, *id]",
		"merge":                "<<: {live_instrumentation: true}",
		"unknown":              "activation: live",
		"name":                 "name: second",
		"cadence":              "update_every: 2",
		"fractional cadence":   "update_every: 1.0",
		"null exclusions":      "exclude_uids: null",
		"mixed list":           "exclude_uids: [10001, '10002']",
		"octal":                "exclude_uids: [01001]",
		"negative":             "exclude_uids: [-1]",
		"root":                 "exclude_uids: [0]",
		"sentinel":             "exclude_uids: [4294967295]",
		"overflow":             "exclude_uids: [4294967296]",
		"duplicate":            "exclude_uids: [10001, 10001]",
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, validator.ValidateJob([]byte(input), "application/yaml"))
			require.Error(t, validator.ValidateFile([]byte("jobs:\n  - "+strings.ReplaceAll(input, "\n", "\n    "))))
		})
	}
	for name, input := range map[string]string{
		"multiple jobs":      "jobs: [{}, {}]",
		"no job":             "jobs: []",
		"empty file":         "",
		"null job":           "jobs: [null]",
		"defaults":           "live_instrumentation: true\njobs: [{}]",
		"duplicate jobs":     "jobs: [{}]\njobs: [{live_instrumentation: true}]",
		"multiple documents": "jobs: [{}]\n---\njobs: [{}]",
		"too large":          "jobs: [{}]\n#" + strings.Repeat("x", 16<<10),
	} {
		t.Run(name, func(t *testing.T) { require.Error(t, validator.ValidateFile([]byte(input))) })
	}
	require.Error(t, validator.ValidateJob([]byte("live_instrumentation: true"), "application/json"))
	require.Error(t, validator.ValidateJob([]byte(`{"live_instrumentation":false,"live_instrumentation":true}`), "application/json"))
	require.NoError(t, validator.ValidateFile([]byte("jobs: [{name: java, update_every: 1, live_instrumentation: true, exclude_uids: [1, 1001]}]")))
}
