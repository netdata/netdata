// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/peercred"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestDefaultJobLoadsAndOpensNothing(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	c.LiveInstrumentation = false
	c.listen = func(string, string) (net.Listener, error) {
		t.Error("the receiver must stay closed")
		return nil, errors.New("closed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, c.Init(ctx))
	require.NoError(t, c.Check(ctx))
	require.NoError(t, c.Collect(ctx))
	var ready bool
	require.NoError(t, c.Run(ctx, func() { ready = true; cancel() }))
	require.True(t, ready)
	require.Empty(t, h.attached())
	require.Empty(t, applications(t, c))
}

func TestRestartRepeatsOnlyRefusedLoads(t *testing.T) {
	for outcome, test := range map[string]struct {
		first  string
		second string
		loads  int
	}{
		protocol.Attached: {first: statusWaitingForData, second: statusWaitingForData, loads: 1},
		protocol.Unknown:  {first: protocol.Unknown, second: statusWaitingForData, loads: 1},
		protocol.Blocked:  {first: protocol.Blocked, second: protocol.Blocked, loads: 2},
	} {
		t.Run(outcome, func(t *testing.T) {
			h := newHost(t)
			h.outcome = outcome
			c, stop := h.start()
			row := waitForStatus(t, c, test.first)
			assert.Equal(t, javafunc.Application{
				Name:       testApplication,
				Instance:   testInstance,
				PID:        h.jvm.PID,
				Status:     test.first,
				HTTP:       row.HTTP,
				Pools:      row.Pools,
				LastSample: "Never",
				Restart:    outcome != protocol.Blocked,
				Detail:     "detail of the helper",
			}, row)
			stop()
			require.Empty(t, applications(t, c))

			c, _ = h.start()
			waitForStatus(t, c, test.second)
			want := protocol.AttachRequest{
				Version:     protocol.Version,
				PID:         h.jvm.PID,
				StartTime:   h.jvm.StartTime,
				UID:         h.jvm.UID,
				GID:         h.jvm.GID,
				Application: testApplication,
			}
			for _, got := range h.attached() {
				assert.Equal(t, want, got)
			}
			assert.Len(t, h.attached(), test.loads)
		})
	}
}

func TestRunLoadsNothingWithoutReceiver(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*Collector)
		err    string
	}{
		"port in use": {
			change: func(*Collector) {},
			err:    "open the Java receiver",
		},
		"unknown connection owners": {
			change: func(c *Collector) {
				c.newPeerLookup = func() (peercred.Lookup, error) { return nil, errors.New("no owners") }
			},
			err: "no owners",
		},
		"started by a user": {
			change: func(c *Collector) { c.isTerminal = func() bool { return true } },
			err:    "interactive",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			listener, err := h.listen("tcp4", "127.0.0.1:338")
			require.NoError(t, err)
			defer listener.Close()
			c := h.collector()
			test.change(c)
			require.ErrorContains(t, c.Run(t.Context(), func() { t.Error("ready") }), test.err)
			require.Empty(t, h.attached())
		})
	}
}

func TestUnreadableHostLoadsNothing(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*host)
		reason string
	}{
		"hidden processes": {
			change: func(h *host) { h.proc.Remove(1) },
			reason: "hidepid",
		},
		// A file, because root can read a directory with any mode.
		"unreadable load history": {
			change: func(h *host) { h.markers = h.markers + "/file" },
			reason: "cannot read the Java load history",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			require.NoError(t, os.WriteFile(h.markers+"/file", nil, 0o600))
			test.change(h)
			c, _ := h.start()
			require.Eventually(t, func() bool {
				_, err := functionDeps{collector: c}.Applications()
				return err != nil
			}, 5*time.Second, 10*time.Millisecond)
			_, err := functionDeps{collector: c}.Applications()
			require.ErrorContains(t, err, test.reason)
			require.Empty(t, h.attached())
		})
	}
}

func TestRestartAcceptsExportBeforeFirstList(t *testing.T) {
	h := newHost(t)
	h.load(h.jvm.ID)
	c := h.collector()
	c.now = func() time.Time { return time.Unix(1791540100, 0) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	body := encodeExport(t, readExport(t))
	// Run calls ready synchronously before its first list.
	err := c.Run(ctx, func() {
		defer cancel()
		resp, err := client.Do(newExportRequest(t, h.address, testInstance, body))
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		snapshot := c.ingress.Snapshot(c.now(), sourceMaxAge)
		require.Len(t, snapshot, 1)
		assert.Equal(t, testApplication, snapshot[0].Name, "the name comes from procfs")
	})
	require.NoError(t, err)
	assert.Empty(t, h.attached())
}

func TestJobReplacementChangesAdmissionsWithoutReloading(t *testing.T) {
	h := newHost(t)
	body := encodeExport(t, readExport(t))
	export := func(c *Collector) int { return sendExport(t, c, testAccount, testInstance, body).Code }
	first, stop := h.start()
	waitForStatus(t, first, statusWaitingForData)
	require.Equal(t, http.StatusOK, export(first))
	stop()

	excluded, stop := h.start("!"+testApplication, "*")
	require.Equal(t, http.StatusForbidden, export(excluded))
	require.True(t, waitForStatus(t, excluded, statusExcluded).Restart)
	stop()

	restored, _ := h.start()
	require.Equal(t, http.StatusOK, export(restored))
	require.Len(t, h.attached(), 1)
}
