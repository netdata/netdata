// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// fakeNdsudoEnv makes the test binary act as ndsudo (see runFakeNdsudo) instead of running the tests.
const fakeNdsudoEnv = "NETDATA_LVM_TEST_FAKE_NDSUDO"

func TestMain(m *testing.M) {
	if _, ok := os.LookupEnv(fakeNdsudoEnv); ok {
		os.Exit(runFakeNdsudo(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeNdsudo knows only the lvs command, as it is named in src/collectors/utils/ndsudo.c, with the columns that a
// report needs to identify a thin pool and show its health and usage.
func runFakeNdsudo(args []string) int {
	want := []string{"lvs-report-json", "--options", "vg_name,lv_name,lv_attr,data_percent,metadata_percent,pool_lv"}
	if !slices.Equal(args, want) {
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %q\n", args)
		return 3
	}
	fmt.Print(lvsOutput(poolRow("vg", "pool", "42.00", "10.00")))
	return 0
}

func TestCollector_RunsLVSThroughNdsudo(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeNdsudoEnv, "1")
	c := New()
	require.NoError(t, c.Init(t.Context()))

	assert.NoError(t, c.Check(t.Context()))
	assert.Equal(t, map[string]poolReadings{
		"vg/pool": {state: "healthy", data: new(int64(4200)), metadata: new(int64(1000))},
	}, newPoller(t, c)())
}
