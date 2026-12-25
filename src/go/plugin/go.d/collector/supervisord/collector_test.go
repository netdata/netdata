// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			config: New().Config,
		},
		"success on a socket path with an '@'": {
			config: Config{
				URL: "unix:///run/supervisor@1.sock",
			},
		},
		"fails on unset 'url'": {
			wantFail: true,
			config: Config{
				URL: "",
			},
		},
		"fails on unsupported 'url' scheme": {
			wantFail: true,
			config: Config{
				URL: "tcp://127.0.0.1:9001/RPC2",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_InitErrorHidesURLPassword(t *testing.T) {
	tests := map[string]struct {
		url     string
		wantErr string
	}{
		"unexpected scheme": {
			url:     "tcp://jdoe:x9k4@127.0.0.1:9001/RPC2",
			wantErr: "unsupported URL scheme 'tcp'",
		},
		"no scheme": {
			url:     "jdoe:x9k4@127.0.0.1/RPC2",
			wantErr: "parse 'url': the URL must start with 'http://' or 'https://'",
		},
		"repeated scheme": {
			url:     "http://http://jdoe:x9k4@127.0.0.1:9001/RPC2",
			wantErr: "parse 'url': the URL must start with 'http://' or 'https://'",
		},
		"cannot be parsed": {
			url:     "http://jdoe:x9%k4@127.0.0.1:9001/RPC2",
			wantErr: "parse 'url': the URL cannot be parsed",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.URL = test.url

			err := collr.Init(t.Context())

			require.ErrorContains(t, err, test.wantErr)
			for _, part := range []string{"x9", "k4"} {
				assert.NotContains(t, err.Error(), part)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, test := range map[string]struct {
		processes []processStatus
		err       error
	}{
		"processes":       {processes: processFixture()},
		"empty inventory": {},
		"RPC failure":     {err: errors.New("RPC unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			client := &mockSupervisorClient{
				processes: test.processes,
				err:       test.err,
			}
			c := newTestCollector(t, client)
			assert.ErrorIs(t, c.Check(t.Context()), test.err)
			assert.Equal(t, 1, client.calls)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	client := &mockSupervisorClient{}
	c.client = client
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.True(t, client.closed)
}

func TestCollector_Collect(t *testing.T) {
	client := &mockSupervisorClient{
		processes: processFixture(),
	}
	c := newTestCollector(t, client)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)

	// The first scheduled poll must use the current inventory, including an empty one.
	client.processes = nil
	poll()
	assertCounts := func(reader metrix.Reader, running, nonRunning float64) {
		t.Helper()
		counts, ok := reader.MeasureSet("summary", nil)
		require.True(t, ok)
		assert.Equal(t, []float64{running, nonRunning}, counts.Values)
	}
	assertCounts(c.MetricStore().Read(), 0, 0)

	client.processes = processFixture()
	poll()
	assertCounts(c.MetricStore().Read(), 2, 3)
	current := c.ChartTemplateSet()
	before := c.MetricStore().Read().CollectMeta()

	client.err = errors.New("RPC failed")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, client.err)
	after := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, before.LastAttemptSeq+1, after.LastAttemptSeq)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	assert.Same(t, current, c.ChartTemplateSet())
	_, fresh := c.MetricStore().Read().MeasureSet("summary", nil)
	assert.False(t, fresh)
	assertCounts(c.MetricStore().Read(metrix.ReadRaw()), 2, 3)

	client.err = nil
	client.processes = client.processes[:1]
	poll()
	assertCounts(c.MetricStore().Read(), 0, 1)
	assert.Equal(t, 5, client.calls)
}

func newTestCollector(t *testing.T, client *mockSupervisorClient) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.client = client
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func processFixture() []processStatus {
	return []processStatus{
		{group: "web", name: "api.00", state: 200, now: 400, stop: 360},
		{group: "web_worker", name: "api.00", state: 20, start: 300, now: 400, stop: 260},
		{group: "web_worker", name: "api_00", state: 100, exitStatus: 7, now: 400, stop: 360},
		{group: "app.one", name: "worker", state: 0, now: 400},
		{group: "app_one", name: "worker", state: 20, start: 300, now: 400},
	}
}

type mockSupervisorClient struct {
	processes []processStatus
	err       error
	calls     int
	closed    bool
}

func (m *mockSupervisorClient) getAllProcessInfo(context.Context) ([]processStatus, error) {
	m.calls++
	return m.processes, m.err
}

func (m *mockSupervisorClient) closeIdleConnections() { m.closed = true }
