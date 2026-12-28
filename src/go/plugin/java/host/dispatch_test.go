// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestProducerLimitCountsLivingMarkers(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, everything)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, fakehost.Application)
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	h.refresh(t.Context())
	req := reg.dispatch()
	require.Nil(t, req)
	rows := applications(t, h)
	require.Len(t, rows, maxProducers+1)
	assert.Equal(t, statusDeferred, rows[0].Status)
	assert.False(t, rows[0].Restart)
	assert.Empty(t, reg.tried)

	// An exit releases one place, although its marker remains until the next load.
	f.Proc.Remove(fakeproc.PID + 1)
	h.refresh(t.Context())
	req = reg.dispatch()
	require.NotNil(t, req)
	assert.Equal(t, f.JVM.ID, req.ID())
}

func TestRefusedLoadIsNotRepeated(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, everything)
	h.refresh(t.Context())
	req := reg.dispatch()
	require.NotNil(t, req)
	require.Empty(t, reg.pending)
	require.True(t, reg.ingress.Admitted(fakehost.Instance), "the agent exports before the helper answers")
	reg.settle(req.ID(), protocol.AttachResult{
		Status: protocol.Blocked,
		Detail: "refused",
	})
	require.False(t, reg.ingress.Admitted(fakehost.Instance))
	h.refresh(t.Context())
	require.Empty(t, reg.pending)
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Blocked, row.Status)
	assert.Equal(t, "refused", row.Detail)
	assert.False(t, row.Restart)

	// The record ends with the process, so a new one can use the same PID.
	f.Proc.Remove(f.JVM.PID)
	f.JVM.StartTime--
	f.Proc.Add(f.JVM)
	h.refresh(t.Context())
	require.Len(t, reg.pending, 1)
	require.Empty(t, reg.tried)
}

func TestLoadWithoutMarkerNeedsRestart(t *testing.T) {
	_, h := newHost(t)
	reg := enroll(h, everything)
	h.refresh(t.Context())
	req := reg.dispatch()
	require.NotNil(t, req)
	// Somebody removed the marker right after the load.
	reg.settle(req.ID(), protocol.AttachResult{
		Status: protocol.Attached,
	})
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Unknown, row.Status)
	assert.Equal(t, detailPriorLoad, row.Detail)
	assert.True(t, row.Restart)
}

func TestUnreadableMarkersStopQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, everything)
	h.refresh(t.Context())
	require.Len(t, reg.pending, 1)
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	require.Nil(t, reg.dispatch())
	require.Empty(t, reg.pending)
	require.Empty(t, reg.tried)
}

// The list fails while the first of two loads is running.
func TestFailedListStopsQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.Application))
	reg := enroll(h, everything)
	h.refresh(t.Context())
	first := reg.dispatch()
	require.NotNil(t, first)

	f.Proc.Remove(1)
	h.refresh(t.Context())
	reg.settle(first.ID(), f.Attach(t.Context(), *first))
	require.Nil(t, reg.dispatch())

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.refresh(t.Context())
	require.ElementsMatch(t, []string{statusWaitingForData, statusQueued}, statuses(applications(t, h)))
	second := reg.dispatch()
	require.NotNil(t, second)
	require.NotEqual(t, first.PID, second.PID)
}
