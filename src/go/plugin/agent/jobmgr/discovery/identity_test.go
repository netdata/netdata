// SPDX-License-Identifier: GPL-3.0-or-later

package discovery

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/stretchr/testify/require"
)

func TestInventoryIndexSeparateOwnersOfOneOutput(t *testing.T) {
	var batches []SourceInventoryBatch
	index := newInventoryTestIndex(t, inventoryTestCommands(nil), func(batch SourceInventoryBatch) (jobmgr.WorkPlan, error) {
		batches = append(batches, batch)
		return jobmgr.WorkPlan{}, nil
	})
	named := inventoryTestConfig("job", confgroup.TypeUser, "shared").SetModule("test")
	single := inventoryTestConfig("test_job", confgroup.TypeUser, "shared").SetModule("test_job")
	observe := func(configs ...confgroup.Config) {
		t.Helper()
		require.NoError(t, index.Apply(t.Context(), []*confgroup.Group{{Source: "shared", Configs: configs}}))
	}

	observe(named, single)
	require.Len(t, batches, 1)
	first := batches[0]
	require.Equal(t, "test_job", first.FullName)
	require.Len(t, first.Observations, 2)
	require.Equal(t, named, first.Observations[0].Candidates[0].Config)
	require.Equal(t, single, first.Observations[1].Candidates[0].Config)
	require.NotEqual(t, first.Observations[0].Sources["shared"], first.Observations[1].Sources["shared"])

	bad, err := single.Clone()
	require.NoError(t, err)
	observe(named, bad.Set("invalid", make(chan struct{})))
	require.Len(t, batches, 1, "the named job cannot turn an invalid single replacement into a removal")
	observe(named)
	require.Len(t, batches, 2)
	require.Len(t, batches[1].Observations, 1)
	require.Empty(t, batches[1].Observations[0].Sources)
	observe(single, named)
	require.Len(t, batches, 3)
	readded := batches[2].Observations[0]
	require.Equal(t, single, readded.Candidates[0].Config)
	require.Greater(t, readded.Sources["shared"], first.Observations[1].Sources["shared"])
	require.Greater(t, readded.Candidates[0].Incarnation, first.Observations[1].Candidates[0].Incarnation)
}
