// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestDefaultOffNeverRunsHelper(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.helper = h
	c.isTerminal = func() bool { return false }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, c.Init(ctx))
	require.NoError(t, c.Check(ctx))
	require.NoError(t, c.Collect(ctx))
	var ready bool
	require.NoError(t, c.Run(ctx, func() { ready = true; cancel() }))
	require.True(t, ready)
	require.NoDirExists(t, runtime.StateDir)
	require.Zero(t, h.count())
	require.Empty(t, applications(c))
}

func TestRunPersistsReceiverAndDoesNotReattach(t *testing.T) {
	for _, outcome := range []string{protocol.Attached, protocol.Unknown, protocol.Blocked} {
		t.Run(outcome, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			h.outcome = outcome
			c, stop := startFixture(t, runtime, h)
			waitForRow(t, c, func(row javafunc.Application) bool {
				return row.Status != "Attaching" && row.Status != "Queued"
			})
			stop()
			before := readState(t, runtime)
			require.Equal(t, 1, h.count())
			require.Len(t, before.Attempts, 1)
			a := before.Attempts[h.processes[0].Instance()]
			require.Len(t, a.Token, 64)
			assert.Equal(t, outcome, a.Status)
			writeProcessStat(t, runtime, a.Process, "S")
			candidate := New(runtime)
			require.NoError(t, candidate.Init(context.Background()))
			require.Equal(t, before, readState(t, runtime), "Init must not mutate or load active ownership")
			second, stopSecond := startFixture(t, runtime, h)
			waitForRow(t, second, func(row javafunc.Application) bool { return row.Status != "Unverified" })
			assert.Equal(t, 1, h.count(), "process identity must never be reinjected after restart")
			assert.Equal(t, before, readState(t, runtime))
			second.mu.Lock()
			_, admitted := second.credentials[hashToken(a.Token)]
			second.mu.Unlock()
			assert.Equal(t, outcome != protocol.Blocked, admitted, "only acknowledged or uncertain attempts may export")
			stopSecond()
		})
	}
}

func TestRunLockAndPortOwnership(t *testing.T) {
	runtime, h := runtimeFixture(t)
	_, stop := startFixture(t, runtime, h)
	require.Eventually(t, func() bool { return h.count() == 1 }, 5*time.Second, 10*time.Millisecond)
	other := fixtureCollector(runtime, h)
	require.ErrorContains(t, other.Run(context.Background(), func() {}), "another java.plugin")
	stop()
	listener, err := net.Listen("tcp4", h.address)
	require.NoError(t, err)
	defer listener.Close()
	require.ErrorContains(t, other.Run(context.Background(), func() {}), "bind persisted")
	assert.Equal(t, 1, h.count())
}

func TestRunRefusesDamagedStateAndInteractiveMutation(t *testing.T) {
	runtime, h := runtimeFixture(t)
	require.NoError(t, os.MkdirAll(runtime.StateDir, 0700))
	path := filepath.Join(runtime.StateDir, "state.json")
	require.NoError(t, os.WriteFile(path, []byte("{damaged"), 0600))
	c := fixtureCollector(runtime, h)
	require.ErrorContains(t, c.Run(context.Background(), func() {}), "attachment state")
	c.isTerminal = func() bool { return true }
	require.ErrorContains(t, c.Run(context.Background(), func() {}), "interactive")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{damaged", string(b))
	assert.Zero(t, h.count())
}

func TestRestartAcceptsRetainedExportBeforeDiscovery(t *testing.T) {
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	writeProcessStat(t, runtime, p, "S")
	first, stop := startFixture(t, runtime, h)
	waitForStatus(t, first, "Waiting for data")
	stop()
	s := readState(t, runtime)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(s.Receiver.Certificate)))
	client := http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs: roots,
			},
		},
	}
	defer client.CloseIdleConnections()
	body := encodeExport(t, readExport(t, p.Instance(), p.Application))
	req := newExportRequest(t, s.Attempts[p.Instance()].Token, body)
	req.URL.Host = h.address
	c := fixtureCollector(runtime, h)
	c.now = func() time.Time { return time.Unix(1791540100, 0) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Run calls ready synchronously before starting its first discovery.
	err := c.Run(ctx, func() {
		defer cancel()
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		rows := applications(c)
		require.Len(t, rows, 1)
		assert.Equal(t, "Unverified", rows[0].Status)
		assert.True(t, rows[0].Restart)
		assert.NotEqual(t, "Never", rows[0].LastSample)
	})
	require.NoError(t, err)
	assert.Equal(t, 1, h.count())
}

func TestJobReplacementChangesAdmissionsWithoutReloading(t *testing.T) {
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	writeProcessStat(t, runtime, p, "S")
	first, stop := startFixture(t, runtime, h)
	waitForStatus(t, first, "Waiting for data")
	token := readState(t, runtime).Attempts[p.Instance()].Token
	body := encodeExport(t, readExport(t, p.Instance(), p.Application))
	export := func(c *Collector) int { return sendExport(t, c, token, body).Code }
	require.Equal(t, http.StatusOK, export(first))
	stop()
	require.Equal(t, http.StatusUnauthorized, export(first))

	excluded, stop := startFixture(t, runtime, h, "!"+p.Application, "*")
	require.Equal(t, http.StatusUnauthorized, export(excluded))
	waitForRow(t, excluded, func(row javafunc.Application) bool { return row.Status == "Excluded" && row.Restart })
	stop()

	restored, stop := startFixture(t, runtime, h)
	require.Equal(t, http.StatusOK, export(restored))
	stop()
	require.Equal(t, 1, h.count())
}
