// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr bool
	}{
		"no host":  {config: Config{Ports: []int{80}}, wantErr: true},
		"no ports": {config: Config{Host: "localhost"}, wantErr: true},
		"TCP only": {config: Config{Host: "localhost", Ports: []int{80, 443}}},
		"UDP only": {config: Config{Host: "localhost", UDPPorts: []int{53}}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	c := New()
	require.Error(t, c.Check(t.Context()))
	c.Host = "localhost"
	c.UDPPorts = []int{53}
	c.scanUDP = func(string, time.Duration) (bool, error) { return false, errors.New("unavailable") }
	require.NoError(t, c.Init(t.Context()))
	require.Error(t, c.Check(t.Context()))

	// A closed port is a measurement. Detection runs outside a store cycle.
	c.scanUDP = func(string, time.Duration) (bool, error) { return false, nil }
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
}

func TestCollector_Collect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		c.Host = "[::1]"
		c.Ports = []int{80, 443}
		c.UDPPorts = []int{80}
		var dialErr error
		c.dialTCP = func(_, addr string, _ time.Duration) (net.Conn, error) {
			if addr == "[::1]:443" {
				return nil, os.ErrDeadlineExceeded
			}
			time.Sleep(12_500 * time.Microsecond)
			return nil, dialErr
		}
		open := true
		c.scanUDP = func(string, time.Duration) (bool, error) { return open, nil }
		require.NoError(t, c.Init(t.Context()))
		require.NoError(t, c.Check(t.Context()))

		time.Sleep(5 * time.Second)
		require.NoError(t, collectCycle(t, c, t.Context()))
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		assertTCP(t, c, "80", "success", 5, 12)
		assertTCP(t, c, "443", "timeout", 5, 0)
		assertUDP(t, c, "80", 1, 0, 5)

		time.Sleep(5 * time.Second)
		dialErr = errors.New("refused")
		open = false
		require.NoError(t, collectCycle(t, c, t.Context()))
		assertTCP(t, c, "80", "failed", 0, 12)
		assertTCP(t, c, "443", "timeout", 10, 0)
		assertUDP(t, c, "80", 0, 1, 0)

		time.Sleep(5 * time.Second)
		dialErr = os.ErrDeadlineExceeded
		require.NoError(t, collectCycle(t, c, t.Context()))
		assertTCP(t, c, "80", "timeout", 0, 12)
		assertUDP(t, c, "80", 0, 1, 5)
	})
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c := New()
	c.Host = "localhost"
	c.UDPPorts = []int{53}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.scanUDP = func(string, time.Duration) (bool, error) {
		cancel()
		return true, nil
	}
	require.NoError(t, c.Init(t.Context()))
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)

	c.scanUDP = func(string, time.Duration) (bool, error) { return false, errors.New("unavailable") }
	require.Error(t, collectCycle(t, c, t.Context()))
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.Zero(t, meta.LastSuccessSeq)

	c.scanUDP = func(string, time.Duration) (bool, error) { return false, nil }
	require.NoError(t, collectCycle(t, c, t.Context()))
	assertUDP(t, c, "53", 0, 1, 0)
}

func TestCollector_UDPListenPermission(t *testing.T) {
	c := New()
	c.Host = "localhost"
	c.Ports = []int{80}
	c.UDPPorts = []int{53, 54, 55}
	c.dialTCP = func(_, _ string, _ time.Duration) (net.Conn, error) { return nil, errors.New("refused") }
	c.scanUDP = func(addr string, _ time.Duration) (bool, error) {
		if addr == "localhost:54" {
			return false, &net.OpError{Op: "listen", Err: errors.New("operation not permitted")}
		}
		return true, nil
	}
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, collectCycle(t, c, t.Context()))
	assertUDP(t, c, "53", 1, 0, 0)
	for _, port := range []string{"54", "55"} {
		_, ok := c.MetricStore().Read().MeasureSet("udp_port", metrix.Labels{"host": c.Host, "port": port})
		assert.False(t, ok, port)
	}

	c.scanUDP = func(string, time.Duration) (bool, error) {
		t.Error("unexpected UDP check after listen permission failure")
		return false, nil
	}
	require.NoError(t, collectCycle(t, c, t.Context()))
	status, ok := c.MetricStore().Read().StateSet("tcp_status", metrix.Labels{"host": c.Host, "port": "80"})
	require.True(t, ok)
	assert.True(t, status.States["failed"])
}

func TestCollector_DuplicateUDPPort(t *testing.T) {
	// The form requires unique ports, but a job file can repeat the same number.
	c := New()
	c.Host = "localhost"
	c.UDPPorts = []int{53, 53}
	c.scanUDP = func(string, time.Duration) (bool, error) { return false, nil }
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	var calls atomic.Int32
	c.scanUDP = func(string, time.Duration) (bool, error) {
		if calls.Add(1)%2 == 0 {
			return false, errors.New("unavailable")
		}
		return true, nil
	}
	require.NoError(t, collectCycle(t, c, t.Context()))
	assertUDP(t, c, "53", 1, 0, 0)
}

func collectCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func assertTCP(t *testing.T, c *Collector, port, state string, duration, latency float64) {
	t.Helper()
	r := c.MetricStore().Read()
	labels := metrix.Labels{"host": c.Host, "port": port}
	status, ok := r.StateSet("tcp_status", labels)
	require.True(t, ok)
	assert.Equal(t, map[string]bool{
		"success": state == "success",
		"failed":  state == "failed",
		"timeout": state == "timeout",
	}, status.States)
	for metric, want := range map[string]float64{"tcp_state_duration": duration, "tcp_latency": latency} {
		got, ok := r.Value(metric, labels)
		require.True(t, ok, metric)
		assert.Equal(t, want, got, metric)
	}
}

func assertUDP(t *testing.T, c *Collector, port string, open, closed, duration float64) {
	t.Helper()
	point, ok := c.MetricStore().Read().MeasureSet("udp_port", metrix.Labels{"host": c.Host, "port": port})
	require.True(t, ok)
	assert.Equal(t, []float64{open, closed, duration}, point.Values)
}
