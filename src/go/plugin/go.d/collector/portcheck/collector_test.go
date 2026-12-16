// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testHost = "192.0.2.1"

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)

	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr bool
	}{
		"no host": {
			config: Config{
				Ports: []int{80},
			},
			wantErr: true,
		},
		"no ports": {
			config: Config{
				Host: testHost,
			},
			wantErr: true,
		},
		"TCP only": {
			config: Config{
				Host:  testHost,
				Ports: []int{80, 443},
			},
		},
		"UDP only": {
			config: Config{
				Host:     testHost,
				UDPPorts: []int{53},
			},
		},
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
	tests := map[string]struct {
		network  *fakeNetwork
		tcpPorts []int
		udpPorts []int
		wantErr  string
	}{
		"open TCP port": {
			network:  &fakeNetwork{},
			tcpPorts: []int{80},
		},
		"failed TCP port": {
			network: &fakeNetwork{
				tcpErr: errRefused,
			},
			tcpPorts: []int{80},
		},
		"open UDP port": {
			network:  &fakeNetwork{},
			udpPorts: []int{53},
		},
		"closed UDP port": {
			network: &fakeNetwork{
				udpClosed: true,
			},
			udpPorts: []int{53},
		},
		"TCP port and no UDP result": {
			network: &fakeNetwork{
				udpErr: errUnavailable,
			},
			tcpPorts: []int{80},
			udpPorts: []int{53},
		},
		"no UDP result": {
			network: &fakeNetwork{
				udpErr: errUnavailable,
			},
			udpPorts: []int{53, 123},
			wantErr:  "no UDP port could be checked: unavailable",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(test.network, test.tcpPorts, test.udpPorts)
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())

			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, test.network.opened.Load(), test.network.closed.Load(), "connections left open")
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &fakeNetwork{
			tcpDelay: 12_900 * time.Microsecond,
		}
		c := newTestCollector(network, []int{80}, []int{53})
		require.NoError(t, c.Init(t.Context()))
		// Detection is the first check, so the time in a status starts here.
		require.NoError(t, c.Check(t.Context()))

		steps := []struct {
			name    string
			network func()
			want    map[string]float64
		}{
			{
				name:    "open ports",
				network: func() {},
				want:    merge(tcpSeries(80, "success", 5, 12.9), udpSeries(53, 1, 0, 5)),
			},
			{
				name:    "failed and closed",
				network: func() { network.tcpErr, network.udpClosed = errRefused, true },
				want:    merge(tcpSeries(80, "failed", 0, gap), udpSeries(53, 0, 1, 0)),
			},
			{
				name:    "still failed, no UDP result",
				network: func() { network.udpErr = errUnavailable },
				want:    merge(tcpSeries(80, "failed", 5, gap), udpSeries(53, gap, gap, gap)),
			},
			{
				name:    "timeout, UDP result is back",
				network: func() { network.tcpErr, network.udpErr = os.ErrDeadlineExceeded, nil },
				want:    merge(tcpSeries(80, "timeout", 0, gap), udpSeries(53, 0, 1, 10)),
			},
			{
				name:    "open ports again",
				network: func() { network.tcpErr, network.udpClosed, network.tcpDelay = nil, false, 104*time.Microsecond },
				want:    merge(tcpSeries(80, "success", 0, 0.104), udpSeries(53, 1, 0, 0)),
			},
		}

		for _, step := range steps {
			time.Sleep(5 * time.Second)
			step.network()

			assert.Equal(t, step.want, collectSeries(t, c), step.name)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		}
	})
}

func TestCollector_UDPPortWithoutAnyResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &fakeNetwork{
			udpErr: errUnavailable,
		}
		c := newTestCollector(network, []int{80}, []int{53})
		require.NoError(t, c.Init(t.Context()))

		assert.Equal(t, tcpSeries(80, "success", 0, 0), collectSeries(t, c))
	})
}

func TestCollector_UDPNotPermitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &fakeNetwork{}
		c := newTestCollector(network, []int{80}, []int{53, 123})
		require.NoError(t, c.Init(t.Context()))
		require.NoError(t, c.Check(t.Context()))

		network.udpErr = errICMPNotPermitted
		want := merge(tcpSeries(80, "success", 0, 0), udpSeries(53, gap, gap, gap), udpSeries(123, gap, gap, gap))
		assert.Equal(t, want, collectSeries(t, c))

		scans := network.udpScans.Load()
		assert.Equal(t, want, collectSeries(t, c))
		assert.Equal(t, scans, network.udpScans.Load(), "UDP ports checked again")
	})
}

func TestCollector_CollectFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	tests := map[string]struct {
		ctx     context.Context
		network *fakeNetwork
		wantErr error
	}{
		"no result": {
			ctx: t.Context(),
			network: &fakeNetwork{
				udpErr: errUnavailable,
			},
			wantErr: errUnavailable,
		},
		"canceled by a check": {
			ctx: ctx,
			network: &fakeNetwork{
				onUDPScan: cancel,
			},
			wantErr: context.Canceled,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(test.network, nil, []int{53})
			require.NoError(t, c.Init(t.Context()))

			require.ErrorIs(t, c.Collect(test.ctx), test.wantErr)

			*test.network = fakeNetwork{}
			assert.Equal(t, udpSeries(53, 1, 0, 0), collectSeries(t, c))
		})
	}
}

func TestCollector_RepeatedPorts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &fakeNetwork{}
		c := newTestCollector(network, []int{80, 443, 80}, []int{53, 53})
		require.NoError(t, c.Init(t.Context()))

		want := merge(tcpSeries(80, "success", 0, 0), tcpSeries(443, "success", 0, 0), udpSeries(53, 1, 0, 0))
		assert.Equal(t, want, collectSeries(t, c))
		assert.EqualValues(t, 2, network.opened.Load())
		assert.EqualValues(t, 1, network.udpScans.Load())
	})
}

func TestCollector_PortAddress(t *testing.T) {
	tests := map[string]string{
		"192.0.2.1":     "192.0.2.1:80",
		"example.com":   "example.com:80",
		"2001:db8::1":   "[2001:db8::1]:80",
		"[2001:db8::1]": "[2001:db8::1]:80",
	}

	for host, want := range tests {
		t.Run(host, func(t *testing.T) {
			c := New()
			c.Host = host

			assert.Equal(t, want, c.portAddress(80))
		})
	}
}

func TestTCPErrorStatus(t *testing.T) {
	tests := map[string]struct {
		err  error
		want string
	}{
		"refused": {
			err:  errRefused,
			want: tcpStatusFailed,
		},
		"unknown host": {
			err: &net.DNSError{
				IsNotFound: true,
			},
			want: tcpStatusFailed,
		},
		"no reply": {
			err:  os.ErrDeadlineExceeded,
			want: tcpStatusTimeout,
		},
		"DNS timeout": {
			err: &net.DNSError{
				IsTimeout: true,
			},
			want: tcpStatusTimeout,
		},
		"kernel timeout": {
			err:  os.NewSyscallError("connect", syscall.ETIMEDOUT),
			want: tcpStatusTimeout,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, tcpErrorStatus(&net.OpError{
				Op:  "dial",
				Err: test.err,
			}))
		})
	}
}

var (
	errUnavailable = errors.New("unavailable")

	errRefused = &net.OpError{
		Op:  "dial",
		Err: os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}
	errICMPNotPermitted = fmt.Errorf("failed to listen for ICMP packets: %w", &net.OpError{
		Op:  "listen",
		Err: os.NewSyscallError("socket", syscall.EPERM),
	})
)

// fakeNetwork answers the checks of every port alike. The zero value has all ports open.
type fakeNetwork struct {
	tcpErr    error
	tcpDelay  time.Duration
	udpErr    error
	udpClosed bool
	onUDPScan func()

	opened   atomic.Int32
	closed   atomic.Int32
	udpScans atomic.Int32
}

func (n *fakeNetwork) dialTCP(string, string, time.Duration) (net.Conn, error) {
	if n.tcpErr != nil {
		return nil, n.tcpErr
	}
	time.Sleep(n.tcpDelay)
	n.opened.Add(1)
	return fakeConn{
		network: n,
	}, nil
}

func (n *fakeNetwork) scanUDP(string, time.Duration) (bool, error) {
	n.udpScans.Add(1)
	if n.onUDPScan != nil {
		n.onUDPScan()
	}
	return !n.udpClosed && n.udpErr == nil, n.udpErr
}

type fakeConn struct {
	net.Conn
	network *fakeNetwork
}

func (c fakeConn) Close() error {
	c.network.closed.Add(1)
	return nil
}

func newTestCollector(network *fakeNetwork, tcpPorts, udpPorts []int) *Collector {
	c := New()
	c.Host = testHost
	c.Ports = tcpPorts
	c.UDPPorts = udpPorts
	c.dialTCP = network.dialTCP
	c.scanUDP = network.scanUDP
	return c
}

// gap stands for a series without a value. No series can be negative.
const gap = -1

func collectSeries(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	values, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)

	series := make(map[string]float64, len(values))
	for name, value := range values {
		if math.IsNaN(value) {
			value = gap
		}
		series[name] = value
	}
	return series
}

func tcpSeries(port int, status string, duration, latency float64) map[string]float64 {
	labels := fmt.Sprintf(`host="%s",port="%d"`, testHost, port)
	latencyName := fmt.Sprintf(`tcp_latency{host="%s",measure_field="latency",port="%d"}`, testHost, port)
	series := map[string]float64{
		"tcp_status_duration{" + labels + "}": duration,
		latencyName:                           latency,
	}
	for _, name := range []string{"success", "failed", "timeout"} {
		active := 0.0
		if name == status {
			active = 1
		}
		series[fmt.Sprintf(`tcp_status{%s,tcp_status="%s"}`, labels, name)] = active
	}
	return series
}

func udpSeries(port int, openFiltered, closed, duration float64) map[string]float64 {
	key := func(field string) string {
		return fmt.Sprintf(`udp_port_%s{host="%s",measure_field="%s",port="%d"}`, field, testHost, field, port)
	}
	return map[string]float64{
		key("open_filtered"):   openFiltered,
		key("closed"):          closed,
		key("status_duration"): duration,
	}
}

func merge(series ...map[string]float64) map[string]float64 {
	merged := make(map[string]float64)
	for _, s := range series {
		maps.Copy(merged, s)
	}
	return merged
}
