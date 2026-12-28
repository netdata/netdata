// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector"
	"github.com/stretchr/testify/assert"
)

func TestProcessServices(t *testing.T) {
	_, shared := collector.NewRegistry(t.TempDir())
	for _, tc := range []struct {
		module   string
		terminal bool
		want     []composition.ProcessService
	}{
		{"all", false, []composition.ProcessService{shared.PlanHistory, shared.SessionHistory, shared.SNMPPublisher}},
		{"", false, []composition.ProcessService{shared.PlanHistory, shared.SessionHistory, shared.SNMPPublisher}},
		{"mssql", false, []composition.ProcessService{shared.SessionHistory, shared.SNMPPublisher}},
		{"postgres", false, []composition.ProcessService{shared.PlanHistory, shared.SNMPPublisher}},
		{"redis", false, []composition.ProcessService{shared.SNMPPublisher}},
		{"all", true, []composition.ProcessService{shared.PlanHistory}},
		{"postgres", true, []composition.ProcessService{shared.PlanHistory}},
		{"mssql", true, nil},
		{"redis", true, nil},
	} {
		assert.Equal(t, tc.want, processServices(shared, tc.module, tc.terminal), "module=%q terminal=%v", tc.module, tc.terminal)
	}
}

func TestModuleRegistryWithSystemdPolicy(t *testing.T) {
	base := collectorapi.Registry{
		"logind": collectorapi.Creator{},
		"other":  collectorapi.Creator{},
	}

	withPolicy := moduleRegistryWithSystemdPolicy(base, 239)
	assert.True(t, withPolicy["logind"].Disabled)
	assert.False(t, withPolicy["other"].Disabled)
	assert.False(t, base["logind"].Disabled, "base registry must remain unchanged")

	withoutPolicy := moduleRegistryWithSystemdPolicy(base, 250)
	assert.False(t, withoutPolicy["logind"].Disabled)
	assert.False(t, withoutPolicy["other"].Disabled)
}
