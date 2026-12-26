// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestMissingProcEntryIsNotProofOfExit(t *testing.T) {
	// hidepid=2 can hide a live application's stat from the Netdata account.
	assert.False(t, processGone(t.TempDir(), protocol.Process{
		PID: os.Getpid(),
	}))
}
