// SPDX-License-Identifier: GPL-3.0-or-later

package snmputils

import (
	"testing"

	"github.com/netdata/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDropMissingOIDAtIndexLimit(t *testing.T) {
	oids := make([]string, 256)
	oids[254] = "1.2.3.254"
	oids[255] = "1.2.3.255"
	status := &gosnmp.StatusError{Status: gosnmp.NoSuchName, Index: 255}

	missing, remaining, ok := DropMissingOID(oids[:255], status)
	require.True(t, ok)
	assert.Equal(t, "1.2.3.254", missing)
	assert.Equal(t, oids[:254], remaining)

	_, _, ok = DropMissingOID(oids, status)
	assert.False(t, ok, "gosnmp reports both index 255 and index 256 as 255")
}
