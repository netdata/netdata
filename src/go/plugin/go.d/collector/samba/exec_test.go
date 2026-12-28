// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNdsudoEnv makes the test binary act as ndsudo (see runFakeNdsudo) instead of running the tests.
const fakeNdsudoEnv = "NETDATA_SAMBA_TEST_FAKE_NDSUDO"

func TestMain(m *testing.M) {
	if _, ok := os.LookupEnv(fakeNdsudoEnv); ok {
		os.Exit(runFakeNdsudo(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeNdsudo knows only the command for the Samba profile, as it is named in src/collectors/utils/ndsudo.c.
func runFakeNdsudo(args []string) int {
	if !slices.Equal(args, []string{"smbstatus-profile"}) {
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %q\n", args)
		return 3
	}
	fmt.Print("smb2_read_count: 7\n")
	return 0
}

func TestNdsudoSmbstatus(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeNdsudoEnv, "1")
	smbstatus := &ndsudoSmbstatus{
		timeout: 10 * time.Second,
	}

	output, err := smbstatus.profile()
	require.NoError(t, err)

	assert.Equal(t, "smb2_read_count: 7\n", string(output))
}
