// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)

	// The form enables retries by default. File jobs opt in.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["tor"], New().Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	assert.ErrorContains(t, c.Init(t.Context()), "address")
	c.Cleanup(t.Context())
}

const fullReply = "250-traffic/read=2048\r\n250-traffic/written=512\r\n250-uptime=37\r\n250 OK\r\n"

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, session("250-uptime=36\r\n250 OK\r\n", fullReply))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	type sample struct {
		value float64
		kind  metrix.MetricKind
	}
	got := make(map[string]sample)
	reader := c.MetricStore().Read()
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		assert.Zero(t, labels.Len())
		meta, ok := reader.SeriesMeta(name, nil)
		require.True(t, ok)
		got[name] = sample{value, meta.Kind}
	})
	assert.Equal(t, map[string]sample{
		"traffic_read_bytes":    {2048, metrix.MetricKindCounter},
		"traffic_written_bytes": {512, metrix.MetricKindCounter},
		"uptime":                {37, metrix.MetricKindGauge},
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	c.Cleanup(t.Context()) // Test cleanup calls it again.
}

func TestCollector_PartialReplies(t *testing.T) {
	// Keep polling beyond both the default chart expiry and the store's series retention.
	const missingCycles = 12
	replies := []string{fullReply}
	for range missingCycles {
		replies = append(replies, "250-uptime=0\r\n250 OK\r\n")
	}
	c := newTestCollector(t, session(append(replies, fullReply)...))
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	for range missingCycles {
		plan := collecttest.CollectPlan(t, c, engine)
		for _, action := range plan.Actions {
			assert.NotEqual(t, chartengine.ActionRemoveChart, action.Kind())
		}
		reader := c.MetricStore().Read()
		_, ok := reader.Value("traffic_read_bytes", nil)
		assert.False(t, ok)
		uptime, ok := reader.Value("uptime", nil)
		assert.True(t, ok)
		assert.Zero(t, uptime)
	}
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		assert.NotEqual(t, chartengine.ActionCreateChart, action.Kind())
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CollectFailureAndRecovery(t *testing.T) {
	for name, reply := range map[string]string{
		"command rejected": "552 Unrecognized key\r\n",
		"invalid line":     "250-invalid\r\n250 OK\r\n",
		"invalid value":    "250-uptime=38\r\n250-traffic/read=bad\r\n250 OK\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, session(fullReply, reply), session("250-uptime=39\r\n250 OK\r\n"))
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			collectFailure(t, c, t.Context())
			value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("uptime", nil)
			require.True(t, ok)
			assert.Equal(t, 37.0, value)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{"uptime": 39}, got)
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, test := range map[string]struct {
		session []exchange
		wantErr string
	}{
		"authentication rejected": {
			session: []exchange{{"AUTHENTICATE", "515 Authentication failed\r\n"}},
			wantErr: "authentication failed",
		},
		"empty reply": {
			session: session("250 OK\r\n"),
			wantErr: "no metrics",
		},
		"connection closed during final status": {
			session: []exchange{authenticate, {getInfo, "250-uptime=10\r\n250 O"}},
			wantErr: "incomplete reply",
		},
		"connection closed during reply": {
			session: []exchange{authenticate, {getInfo, "250-uptime=10\r\n"}},
			wantErr: "incomplete reply",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.session, test.session)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			c.Cleanup(t.Context())
			assert.ErrorContains(t, collectFailure(t, c, t.Context()), test.wantErr)
		})
	}
}

func TestCollector_CleanupStalledQuit(t *testing.T) {
	// The server waits for the client to close. Its deadline expires first if QUIT uses the polling timeout.
	c := newTestCollector(t, []exchange{authenticate, {getInfo, fullReply}, {"QUIT", ""}})
	c.Timeout = confopt.Duration(time.Minute)
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
}

func TestCollector_ConnectionRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	c := New()
	c.Address = ln.Addr().String()
	require.NoError(t, ln.Close())
	require.NoError(t, c.Init(t.Context()))
	assert.Error(t, c.Check(t.Context()))
	collectFailure(t, c, t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Canceled(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, collectFailure(t, c, ctx), context.Canceled)
}

func collectFailure(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	before := store.Read().CollectMeta()
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.Error(t, err)
	after := store.Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	return err
}

type exchange struct {
	command string
	reply   string
}

const getInfo = "GETINFO traffic/read traffic/written uptime"

var authenticate = exchange{"AUTHENTICATE", "250 OK\r\n"}

func session(replies ...string) []exchange {
	steps := []exchange{authenticate}
	for _, reply := range replies {
		steps = append(steps, exchange{getInfo, reply})
	}
	return append(steps, exchange{"QUIT", "250 closing connection\r\n"})
}

func newTestCollector(t *testing.T, sessions ...[]exchange) *Collector {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		for _, steps := range sessions {
			if err := serveSession(ln, steps); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	c := New()
	c.Address = ln.Addr().String()
	t.Cleanup(func() {
		c.Cleanup(context.Background())
		_ = ln.Close()
		assert.NoError(t, <-done)
	})
	require.NoError(t, c.Init(t.Context()))
	return c
}

func serveSession(ln net.Listener, steps []exchange) error {
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	scanner := bufio.NewScanner(conn)
	for _, step := range steps {
		if !scanner.Scan() {
			return fmt.Errorf("connection ended before %s", step.command)
		}
		if scanner.Text() != step.command {
			return fmt.Errorf("expected %s, got %s", step.command, scanner.Text())
		}
		if step.reply == "" {
			_, err := io.Copy(io.Discard, conn)
			return err
		}
		if _, err := io.WriteString(conn, step.reply); err != nil {
			return err
		}
	}
	return nil
}
