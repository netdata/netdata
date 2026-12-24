// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func writeProcessStat(t *testing.T, runtime RuntimeConfig, p protocol.Process, state string) {
	t.Helper()
	pid := strconv.Itoa(p.PID)
	dir := filepath.Join(runtime.ProcDir, pid)
	require.NoError(t, os.MkdirAll(dir, 0700))
	stat := pid + " (java) " + state + " " + strings.Repeat("0 ", 18) + strconv.FormatUint(p.StartTime, 10)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0600))
}

func TestMissingProcEntryIsNotProofOfExit(t *testing.T) {
	// hidepid=2 can hide a live application's stat from the Netdata account.
	assert.False(t, processGone(t.TempDir(), protocol.Process{PID: os.Getpid()}))
}

func fixtureExport(t *testing.T, p protocol.Process, token string) *http.Request {
	t.Helper()
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	data = bytes.ReplaceAll(data, []byte("fixture-instance"), []byte(p.Instance()))
	data = bytes.ReplaceAll(data, []byte("fixture-service"), []byte(p.Application))
	var export collectorv1.ExportMetricsServiceRequest
	require.NoError(t, protojson.Unmarshal(data, &export))
	wire, err := proto.Marshal(&export)
	require.NoError(t, err)
	url := "https://127.0.0.1:" + strconv.Itoa(int(protocol.Port)) + "/v1/metrics"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(wire))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("x-netdata-java-token", token)
	return req
}

func TestRestartAcceptsRetainedExportBeforeDiscovery(t *testing.T) {
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	writeProcessStat(t, runtime, p, "S")
	first, stop := startFixture(t, runtime, h)
	require.Eventually(t, func() bool {
		rows := first.Applications()
		return len(rows) == 1 && rows[0].Status == "Waiting for data"
	}, 5*time.Second, 10*time.Millisecond)
	stop()
	s := readState(t, runtime)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(s.Receiver.Certificate)))
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer client.CloseIdleConnections()
	req := fixtureExport(t, p, s.Attempts[p.Instance()].Token)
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
		rows := c.Applications()
		require.Len(t, rows, 1)
		assert.Equal(t, "Unverified", rows[0].Status)
		assert.True(t, rows[0].Restart)
		assert.NotEqual(t, "Never", rows[0].LastSample)
	})
	require.NoError(t, err)
	assert.Equal(t, 1, h.count())
}

func TestDiscoveryConfirmsPIDReuseWhenLocalStatIsUnreadable(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := fixtureCollector(runtime, h)
	old := h.processes[0]
	policy := consent.Policy{Enabled: true}
	j, err := openJournal(runtime.StateDir, old.BootID)
	require.NoError(t, err)
	defer j.close()

	// Occupy all but one slot with existing loads, then admit the original JVM.
	var peers []protocol.Process
	for i := 1; i < maxProducers; i++ {
		p := old
		p.PID += i
		p.PriorLoad = true
		peers = append(peers, p)
	}
	scan := func(p protocol.Process, active string) []protocol.Process {
		t.Helper()
		pending, err := c.reconcile(j, append(peers, p), policy, active)
		require.NoError(t, err)
		return pending
	}
	req, err := c.dispatch(t.Context(), j, scan(old, ""))
	require.NoError(t, err)
	require.NotNil(t, req)
	require.Len(t, c.credentials, 1)

	// A directory in place of stat prevents even root from reading local birth ticks.
	require.NoError(t, os.MkdirAll(filepath.Join(runtime.ProcDir, strconv.Itoa(old.PID), "stat"), 0700))
	next := old
	next.StartTime++
	scan(next, old.Instance())
	_, active := j.state.Attempts[old.Instance()]
	require.True(t, active, "keep an in-flight attempt until acknowledgement")
	require.NoError(t, c.acknowledge(j, old.Instance(), protocol.AttachResult{Status: protocol.Attached}))

	pending := scan(next, "")
	_, retained := readState(t, runtime).Attempts[old.Instance()]
	require.False(t, retained)
	require.NotContains(t, c.targets, old.Instance())
	require.Empty(t, c.credentials)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req, "the replacement must be able to use the released slot")
	require.Equal(t, next.Instance(), req.Instance())
}

func TestRetainAdmissionWithoutConfirmedPIDReuse(t *testing.T) {
	for name, observation := range map[string]struct {
		markerOnly bool
	}{
		"earlier scan":                         {},
		"later marker without process details": {markerOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := fixtureCollector(runtime, h)
			p := h.processes[0]
			j, err := openJournal(runtime.StateDir, p.BootID)
			require.NoError(t, err)
			defer j.close()
			req, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.NotNil(t, req)
			require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Attached}))
			require.NoError(t, os.MkdirAll(filepath.Join(runtime.ProcDir, strconv.Itoa(p.PID), "stat"), 0700))
			other := p
			if observation.markerOnly {
				other.StartTime++
				other.Application, other.PriorLoad = "", true
			} else {
				other.StartTime--
			}
			_, err = c.reconcile(j, []protocol.Process{other}, consent.Policy{Enabled: true}, "")
			require.NoError(t, err)
			require.Equal(t, protocol.Attached, j.state.Attempts[p.Instance()].Status)
			require.Len(t, c.credentials, 1)
			require.Equal(t, "Unverified", c.targets[p.Instance()].Status)
		})
	}
}

func TestLostJournalRecoversMarkersBeforeDispatch(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.readPolicy = enabledPolicy
	j, err := openJournal(runtime.StateDir, "boot-one")
	require.NoError(t, err)
	defer j.close()
	// The first candidate has no marker. All prior attempts sort after it.
	found := h.processes
	for i := range maxProducers {
		p := h.processes[0]
		p.PID += i + 1
		p.PriorLoad = true
		if i == 0 {
			p.Eligible, p.Reason = false, "Java executable has been replaced"
		}
		writeProcessStat(t, runtime, p, "S")
		found = append(found, p)
	}
	policy := consent.Policy{Enabled: true}
	pending, err := c.reconcile(j, found, policy, "")
	require.NoError(t, err)
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	assert.True(t, req == nil, "all producer slots are occupied by possible loads")
	assert.Zero(t, len(c.credentials))
	rows := c.Applications()
	require.Len(t, rows, maxProducers+1)
	assert.Equal(t, "Deferred", rows[0].Status)
	assert.False(t, rows[0].Restart)
	for _, row := range rows[1:] {
		assert.True(t, row.Restart)
	}
	s, err := readJournal(runtime.StateDir)
	require.NoError(t, err)
	require.Equal(t, maxProducers, len(s.Attempts))
	for _, a := range s.Attempts {
		assert.Empty(t, a.Token)
	}
	// A later partial discovery must not free a slot or issue credentials.
	pending, err = c.reconcile(j, h.processes, policy, "")
	require.NoError(t, err)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	assert.True(t, req == nil)
	assert.Zero(t, len(c.credentials))
	// A confirmed exit permits exactly the unmarked candidate.
	writeProcessStat(t, runtime, found[1], "Z")
	pending, err = c.reconcile(j, h.processes, policy, "")
	require.NoError(t, err)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	assert.Equal(t, found[0].PID, req.PID)
}

func TestMarkerPreservesKnownOutcomes(t *testing.T) {
	for _, outcome := range []string{protocol.Attached, protocol.Unknown} {
		t.Run(outcome, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := New(runtime)
			c.readPolicy = enabledPolicy
			j, err := openJournal(runtime.StateDir, "boot-one")
			require.NoError(t, err)
			defer j.close()
			policy := consent.Policy{Enabled: true}
			pending, err := c.reconcile(j, h.processes, policy, "")
			require.NoError(t, err)
			req, err := c.dispatch(t.Context(), j, pending)
			require.NoError(t, err)
			require.NotNil(t, req)
			require.NoError(t, c.acknowledge(j, req.Instance(), protocol.AttachResult{Status: outcome}))
			p := h.processes[0]
			p.PriorLoad = true
			marker := protocol.Process{PID: p.PID, StartTime: p.StartTime, BootID: p.BootID, PriorLoad: true}
			for _, scan := range []protocol.Process{marker, p} {
				pending, err = c.reconcile(j, []protocol.Process{scan}, policy, "")
				require.NoError(t, err)
				assert.Empty(t, pending)
				rows := c.Applications()
				require.Len(t, rows, 1)
				assert.Equal(t, p.Application, rows[0].Name)
				assert.Equal(t, outcome != protocol.Blocked, rows[0].Restart)
				assert.Equal(t, outcome != protocol.Blocked, len(c.credentials) == 1)
				assert.Equal(t, outcome, j.state.Attempts[p.Instance()].Status)
			}
		})
	}
}

func TestPriorLoadOverridesEarlierRefusal(t *testing.T) {
	for _, partial := range []bool{false, true} {
		runtime, h := runtimeFixture(t)
		c := New(runtime)
		c.readPolicy = enabledPolicy
		j, err := openJournal(runtime.StateDir, "boot-one")
		require.NoError(t, err)
		t.Cleanup(j.close)
		p := h.processes[0]
		req, err := c.dispatch(t.Context(), j, []protocol.Process{p})
		require.NoError(t, err)
		require.NotNil(t, req)
		require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Blocked}))
		// A second state directory loaded the JVM after our original refusal.
		if partial {
			p = protocol.Process{BootID: p.BootID, PID: p.PID, StartTime: p.StartTime}
		}
		p.PriorLoad = true
		pending, err := c.reconcile(j, []protocol.Process{p}, consent.Policy{Enabled: true}, "")
		require.NoError(t, err)
		require.Empty(t, pending)
		after, err := readJournal(runtime.StateDir)
		require.NoError(t, err)
		a := after.Attempts[p.Instance()]
		assert.Empty(t, a.Token)
		assert.Equal(t, protocol.Unknown, a.Status)
		assert.True(t, c.Applications()[0].Restart)
		assert.Empty(t, c.credentials)
	}
}

func TestVersionRefusalSurvivesRediscovery(t *testing.T) {
	for name, detail := range map[string]string{
		"stack":   "Unsupported Spring Boot, Tomcat or HikariCP application",
		"runtime": "Unsupported JVM version or vendor",
	} {
		t.Run(name, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := New(runtime)
			c.readPolicy = enabledPolicy
			p := h.processes[0]
			j, err := openJournal(runtime.StateDir, p.BootID)
			require.NoError(t, err)
			defer j.close()
			req, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.NotNil(t, req)
			outcome := protocol.AttachResult{Status: protocol.Blocked, Detail: detail}
			require.NoError(t, c.acknowledge(j, p.Instance(), outcome))

			pending, err := c.reconcile(j, h.processes, consent.Policy{Enabled: true}, "")
			require.NoError(t, err)
			require.Empty(t, pending)
			// A stale queue must not turn a refusal into a second attempt.
			repeat, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.Nil(t, repeat)
			require.Empty(t, c.credentials)
			state, err := readJournal(runtime.StateDir)
			require.NoError(t, err)
			require.Equal(t, attempt{
				Process: p, Token: req.Token, Status: outcome.Status, Detail: detail,
			}, state.Attempts[p.Instance()])
		})
	}
}

func TestMarkerRecoveryAtAttemptLimit(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.readPolicy = enabledPolicy
	j, err := openJournal(runtime.StateDir, "boot-one")
	require.NoError(t, err)
	defer j.close()
	var found []protocol.Process
	for i := range maxAttempts {
		p := h.processes[0]
		p.PID += i
		token, err := newToken()
		require.NoError(t, err)
		j.state.Attempts[p.Instance()] = attempt{Process: p, Token: token, Status: protocol.Blocked}
		found = append(found, p)
	}
	require.NoError(t, j.save())
	extra := h.processes[0]
	extra.PID += maxAttempts
	extra.PriorLoad = true
	_, err = c.reconcile(j, append(found, extra), consent.Policy{Enabled: true}, "")
	require.NoError(t, err)
	after, err := readJournal(runtime.StateDir)
	require.NoError(t, err)
	assert.True(t, after.Attempts[extra.Instance()].Process.PriorLoad)
	candidate := extra
	candidate.PID++
	candidate.PriorLoad = false
	req, err := c.dispatch(t.Context(), j, []protocol.Process{candidate})
	require.NoError(t, err)
	assert.Nil(t, req)
}
