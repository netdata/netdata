// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"testing"
	"time"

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
		{"all", false, []composition.ProcessService{shared.PlanHistory, shared.SNMPPublisher}},
		{"", false, []composition.ProcessService{shared.PlanHistory, shared.SNMPPublisher}},
		{"postgres", false, []composition.ProcessService{shared.PlanHistory, shared.SNMPPublisher}},
		{"redis", false, []composition.ProcessService{shared.SNMPPublisher}},
		{"all", true, []composition.ProcessService{shared.PlanHistory}},
		{"postgres", true, []composition.ProcessService{shared.PlanHistory}},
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

func TestCollectionOffset(t *testing.T) {
	for _, test := range []struct {
		interval int
		window   time.Duration
	}{
		{interval: 1, window: 200 * time.Millisecond},
		{interval: 5, window: time.Second},
		{interval: 30, window: 6 * time.Second},
		{interval: 50, window: 10 * time.Second},
		{interval: 300, window: 10 * time.Second},
	} {
		t.Run(fmt.Sprint(test.interval), func(t *testing.T) {
			var minOffset, maxOffset time.Duration = test.window, 0
			for i := range 64 {
				name := fmt.Sprintf("httpcheck_job%d", i)
				got := collectionOffset(name, test.interval)
				if got < 0 || got >= test.window || got != collectionOffset(name, test.interval) {
					t.Fatalf("%s: unstable or out-of-range offset %s for window %s", name, got, test.window)
				}
				minOffset = min(minOffset, got)
				maxOffset = max(maxOffset, got)
			}
			if maxOffset-minOffset < test.window/2 {
				t.Fatalf("offsets span %s of a %s window", maxOffset-minOffset, test.window)
			}
		})
	}
}
