// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestProducerLimitCountsLivingMarkers(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, testAccount, testApplication)
		h.mark(p.ID)
		h.proc.Add(p)
	}
	tried := make(attempts)
	req, _ := c.dispatch(tried, c.refresh(t.Context(), tried))
	require.Nil(t, req)
	rows := applications(t, c)
	require.Len(t, rows, maxProducers+1)
	assert.Equal(t, statusDeferred, rows[0].Status)
	assert.False(t, rows[0].Restart)
	assert.Empty(t, tried)

	// An exit releases one place, although its marker remains until the next load.
	h.proc.Remove(fakeproc.PID + 1)
	req, _ = c.dispatch(tried, c.refresh(t.Context(), tried))
	require.NotNil(t, req)
	assert.Equal(t, h.jvm.ID, req.ID())
}

func TestRefusedLoadIsNotRepeated(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	tried := make(attempts)
	pending := c.refresh(t.Context(), tried)
	req, rest := c.dispatch(tried, pending)
	require.NotNil(t, req)
	require.Empty(t, rest)
	require.True(t, c.ingress.Admitted(testInstance), "the agent exports before the helper answers")
	c.settle(tried, req.ID(), protocol.AttachResult{
		Status: protocol.Blocked,
		Detail: "refused",
	})
	require.False(t, c.ingress.Admitted(testInstance))
	require.Empty(t, c.refresh(t.Context(), tried))
	row := applications(t, c)[0]
	assert.Equal(t, protocol.Blocked, row.Status)
	assert.Equal(t, "refused", row.Detail)
	assert.False(t, row.Restart)

	// The record ends with the process, so a new one can use the same PID.
	h.proc.Remove(h.jvm.PID)
	h.jvm.StartTime--
	h.proc.Add(h.jvm)
	require.Len(t, c.refresh(t.Context(), tried), 1)
	require.Empty(t, tried)
}

func TestLoadWithoutMarkerNeedsRestart(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	tried := make(attempts)
	req, _ := c.dispatch(tried, c.refresh(t.Context(), tried))
	require.NotNil(t, req)
	// Somebody removed the marker right after the load.
	c.settle(tried, req.ID(), protocol.AttachResult{Status: protocol.Attached})
	row := applications(t, c)[0]
	assert.Equal(t, protocol.Unknown, row.Status)
	assert.Equal(t, detailPriorLoad, row.Detail)
	assert.True(t, row.Restart)
}

func TestUnreadableMarkersStopQueuedLoads(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	tried := make(attempts)
	pending := c.refresh(t.Context(), tried)
	require.Len(t, pending, 1)
	c.markerDir = h.proc.Dir + "/uptime"
	req, rest := c.dispatch(tried, pending)
	require.Nil(t, req)
	require.Empty(t, rest)
	require.Empty(t, tried)
}
