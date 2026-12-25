// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataCommonStats, _          = os.ReadFile("testdata/stats/common.txt")
	dataExtendedStats, _        = os.ReadFile("testdata/stats/extended.txt")
	dataLifeCycleCumulative1, _ = os.ReadFile("testdata/stats/lifecycle/cumulative/extended1.txt")
	dataLifeCycleCumulative2, _ = os.ReadFile("testdata/stats/lifecycle/cumulative/extended2.txt")
	dataLifeCycleCumulative3, _ = os.ReadFile("testdata/stats/lifecycle/cumulative/extended3.txt")
	dataLifeCycleReset1, _      = os.ReadFile("testdata/stats/lifecycle/reset/extended1.txt")
	dataLifeCycleReset2, _      = os.ReadFile("testdata/stats/lifecycle/reset/extended2.txt")
	dataLifeCycleReset3, _      = os.ReadFile("testdata/stats/lifecycle/reset/extended3.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":           dataConfigJSON,
		"dataConfigYAML":           dataConfigYAML,
		"dataCommonStats":          dataCommonStats,
		"dataExtendedStats":        dataExtendedStats,
		"dataLifeCycleCumulative1": dataLifeCycleCumulative1,
		"dataLifeCycleCumulative2": dataLifeCycleCumulative2,
		"dataLifeCycleCumulative3": dataLifeCycleCumulative3,
		"dataLifeCycleReset1":      dataLifeCycleReset1,
		"dataLifeCycleReset2":      dataLifeCycleReset2,
		"dataLifeCycleReset3":      dataLifeCycleReset3,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	collr := prepareNonTLSUnbound()

	assert.NoError(t, collr.Init(context.Background()))
}

func TestCollector_Init_SetEverythingFromUnboundConf(t *testing.T) {
	collr := New()
	collr.ConfPath = "testdata/unbound.conf"
	expectedConfig := Config{
		Address:    "10.0.0.1:8954",
		ConfPath:   collr.ConfPath,
		Timeout:    collr.Timeout,
		Cumulative: true,
		UseTLS:     false,
		TLSConfig: tlscfg.TLSConfig{
			TLSCert:            "/etc/unbound/unbound_control_other.pem",
			TLSKey:             "/etc/unbound/unbound_control_other.key",
			InsecureSkipVerify: collr.TLSConfig.InsecureSkipVerify,
		},
	}

	assert.NoError(t, collr.Init(context.Background()))
	assert.Equal(t, expectedConfig, collr.Config)
}

func TestCollector_Init_DisabledInUnboundConf(t *testing.T) {
	collr := prepareNonTLSUnbound()
	collr.ConfPath = "testdata/unbound_disabled.conf"

	assert.Error(t, collr.Init(context.Background()))
}

func TestCollector_Init_RemoteAddressIgnoresDisabledUnboundConf(t *testing.T) {
	collr := prepareNonTLSUnbound()
	collr.Address = "203.0.113.11:8953"
	collr.ConfPath = "testdata/unbound_disabled.conf"

	assert.NoError(t, collr.Init(context.Background()))
}

func TestCollector_initConfig_ConfPathAppliesOnlyToLocalAddress(t *testing.T) {
	tests := map[string]struct {
		address       string
		confPath      string
		interfacesErr bool
		wantEnabled   bool
		wantApplied   bool
	}{
		"remote IPv4":                          {address: "203.0.113.11:8953", confPath: "testdata/unbound.conf", wantEnabled: true},
		"remote IPv6":                          {address: "[2001:db8::1]:8953", confPath: "testdata/unbound.conf", wantEnabled: true},
		"remote hostname":                      {address: "unbound.example.com:8953", confPath: "testdata/unbound.conf", wantEnabled: true},
		"remote hostname without port":         {address: "unbound.example.com", confPath: "testdata/unbound.conf", wantEnabled: true},
		"remote with tcp scheme":               {address: "tcp://198.51.100.7:8953", confPath: "testdata/unbound.conf", wantEnabled: true},
		"remote with control disabled":         {address: "203.0.113.11:8953", confPath: "testdata/unbound_disabled.conf", wantEnabled: true},
		"loopback IPv4":                        {address: "127.0.0.1:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv4 other":                  {address: "127.0.0.2:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv4 with tcp scheme":        {address: "tcp://127.0.0.1:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv4 without port":           {address: "127.0.0.1", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv6":                        {address: "[::1]:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv6 without port":           {address: "::1", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback IPv6 bracketed no port":      {address: "[::1]", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"unspecified IPv4":                     {address: "0.0.0.0:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"unspecified IPv6":                     {address: "[::]:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"empty host":                           {address: ":8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"localhost":                            {address: "localhost:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"localhost uppercase":                  {address: "LOCALHOST:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"localhost without port":               {address: "localhost", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"unix socket":                          {address: "/var/run/unbound.sock", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"unix socket with scheme":              {address: "unix:///var/run/unbound.sock", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"loopback with control disabled":       {address: "127.0.0.1:8953", confPath: "testdata/unbound_disabled.conf", wantEnabled: false},
		"host interface IPv4":                  {address: "192.0.2.10:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"host interface IPv4 without port":     {address: "192.0.2.10", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"host interface IPv6":                  {address: "[2001:db8::10]:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"host interface IPv6 with zone":        {address: "[fe80::10%eth0]:8953", confPath: "testdata/unbound.conf", wantEnabled: true, wantApplied: true},
		"host interface with control disabled": {address: "192.0.2.10:8953", confPath: "testdata/unbound_disabled.conf", wantEnabled: false},
		"same subnet, not an interface IP":     {address: "192.0.2.11:8953", confPath: "testdata/unbound.conf", wantEnabled: true},
		"interface list unavailable":           {address: "192.0.2.10:8953", confPath: "testdata/unbound.conf", interfacesErr: true, wantEnabled: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Address = test.address
			collr.ConfPath = test.confPath
			collr.interfaceAddrs = func() ([]net.Addr, error) {
				if test.interfacesErr {
					return nil, errors.New("mock interface addresses error")
				}
				return []net.Addr{
					&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
					&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
					&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
					&net.IPNet{IP: net.ParseIP("fe80::10"), Mask: net.CIDRMask(64, 128)},
				}, nil
			}

			want := collr.Config
			if test.wantApplied {
				// Values from the remote-control and server sections of testdata/unbound.conf.
				want.Address = "10.0.0.1:8954"
				want.Cumulative = true
				want.UseTLS = false
				want.TLSCert = "/etc/unbound/unbound_control_other.pem"
				want.TLSKey = "/etc/unbound/unbound_control_other.key"
			}

			assert.Equal(t, test.wantEnabled, collr.initConfig())
			assert.Equal(t, want, collr.Config)
		})
	}
}

func TestCollector_Init_HandleEmptyConfig(t *testing.T) {
	collr := prepareNonTLSUnbound()
	collr.ConfPath = "testdata/unbound_empty.conf"

	assert.NoError(t, collr.Init(context.Background()))
}

func TestCollector_Init_HandleNonExistentConfig(t *testing.T) {
	collr := prepareNonTLSUnbound()
	collr.ConfPath = "testdata/unbound_non_existent.conf"

	assert.NoError(t, collr.Init(context.Background()))
}

func prepareNonTLSUnbound() *Collector {
	collr := New()
	collr.ConfPath = ""
	collr.UseTLS = false

	return collr
}

type mockUnboundClient struct {
	data                   []byte
	connectErr, commandErr error
	command                string
	disconnects            int
	onCommand              func()
}

func (m *mockUnboundClient) Connect() error { return m.connectErr }

func (m *mockUnboundClient) Disconnect() error {
	m.disconnects++
	return nil
}

func (m *mockUnboundClient) Command(command string, process socket.Processor) error {
	m.command = command
	if m.onCommand != nil {
		m.onCommand()
	}
	sc := bufio.NewScanner(bytes.NewReader(m.data))
	for sc.Scan() {
		more, err := process(sc.Bytes())
		if err != nil || !more {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return m.commandErr
}

func newTestCollector(t *testing.T, cumulative bool, client *mockUnboundClient) *Collector {
	t.Helper()
	c := prepareNonTLSUnbound()
	c.Cumulative = cumulative
	require.NoError(t, c.Init(t.Context()))
	c.client = client
	return c
}

func TestCollector_Cleanup(t *testing.T) {
	c := prepareNonTLSUnbound()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, cumulative := range map[string]bool{"reset": false, "cumulative": true} {
		t.Run(name, func(t *testing.T) {
			client := &mockUnboundClient{data: dataExtendedStats}
			c := newTestCollector(t, cumulative, client)
			require.NoError(t, c.Check(t.Context()))
			assert.Equal(t, "UBCT1 stats_noreset\n", client.command)
			assert.Equal(t, 1, client.disconnects)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			// A category known only from detection is zero after a reset and unknown in a cumulative reply.
			client.data = dataCommonStats
			poll := newPoller(t, c)
			poll()
			reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
			queries := categoryValue(t, reader, "query_type", "A")
			if cumulative {
				assert.True(t, math.IsNaN(queries))
				assert.Zero(t, fieldValue(t, reader, "total", "recursion.time.avg"))
			} else {
				assert.Zero(t, queries)
				assert.Equal(t, 907.0, fieldValue(t, reader, "total", "recursion.time.avg"))
			}
			assert.True(t, math.IsNaN(fieldValue(t, reader, "extended", "mem.cache.message")))
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		data     []byte
		extended bool
	}{
		"common":   {data: dataCommonStats},
		"extended": {data: dataExtendedStats, extended: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := &mockUnboundClient{data: tc.data}
			c := newTestCollector(t, false, client)
			newPoller(t, c)()
			assert.Equal(t, "UBCT1 stats\n", client.command)
			assert.Equal(t, 1, client.disconnects)
			r := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
			assert.Equal(t, 44.0, fieldValue(t, r, "total", "num.queries"))
			assert.Equal(t, 28.0, fieldValue(t, r, "thread0", "num.queries"))
			assert.Equal(t, 16.0, fieldValue(t, r, "thread1", "num.queries"))
			assert.Equal(t, 857.0, fieldValue(t, r, "thread0", "requestlist.avg"))
			assert.Equal(t, 88.0, fieldValue(t, r, "uptime", "seconds"))
			_, ok := c.MetricStore().Read().MeasureSet("extended", nil)
			assert.Equal(t, tc.extended, ok)
			if tc.extended {
				assert.Equal(t, 90357.0, fieldValue(t, r, "extended", "mem.cache.message"))
				assert.True(t, math.IsNaN(fieldValue(t, r, "extended", "mem.mod.ipsecmod")))
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func TestCollector_StatisticsModes(t *testing.T) {
	type readings struct {
		queries, avg, median, requestList float64
		a, classIN, opcodeQuery, noError  float64
	}
	for name, tc := range map[string]struct {
		cumulative bool
		command    string
		replies    [][]byte
		want       []readings
	}{
		"reset fills suppressed categories with zero": {
			command: "UBCT1 stats\n",
			replies: [][]byte{dataLifeCycleReset1, dataLifeCycleReset2, dataLifeCycleReset3},
			want: []readings{
				{100, 730, 28, 0, 30, 100, 100, 90},
				{},
				{70, 336, 49, 714, 20, 70, 70, 60},
			},
		},
		"cumulative suppresses stale timings when cache misses do not advance": {
			cumulative: true,
			command:    "UBCT1 stats_noreset\n",
			replies:    [][]byte{dataLifeCycleCumulative1, dataLifeCycleCumulative2, dataLifeCycleCumulative3},
			want: []readings{
				{200, 516, 348, 157, 60, 200, 200, 184},
				{290, 0, 0, 0, 90, 290, 290, 274},
				{360, 450, 306, 192, 120, 360, 360, 334},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := &mockUnboundClient{}
			c := newTestCollector(t, tc.cumulative, client)
			poll := newPoller(t, c)
			for i, data := range tc.replies {
				client.data = data
				poll()
				assert.Equal(t, tc.command, client.command)
				r := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
				got := readings{
					queries:     fieldValue(t, r, "total", "num.queries"),
					avg:         fieldValue(t, r, "total", "recursion.time.avg"),
					median:      fieldValue(t, r, "total", "recursion.time.median"),
					requestList: fieldValue(t, r, "total", "requestlist.avg"),
					a:           categoryValue(t, r, "query_type", "A"),
					classIN:     categoryValue(t, r, "query_class", "IN"),
					opcodeQuery: categoryValue(t, r, "query_opcode", "QUERY"),
					noError:     categoryValue(t, r, "answer_rcode", "NOERROR"),
				}
				assert.Equal(t, tc.want[i], got, "poll %d", i+1)
				if i == 1 && tc.cumulative {
					assert.Zero(t, fieldValue(t, r, "thread0", "recursion.time.avg"))
				}
				if !tc.cumulative {
					assert.Equal(t, []float64{10, 0, 10}[i], categoryValue(t, r, "answer_rcode", "nodata"))
				}
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func fieldValue(t *testing.T, r metrix.Reader, metric, field string) float64 {
	t.Helper()
	v, ok := r.Value(metric+"_"+field, metrix.Labels{metrix.MeasureSetFieldLabel: field})
	require.True(t, ok, "%s %s", metric, field)
	return v
}

func categoryValue(t *testing.T, r metrix.Reader, metric, name string) float64 {
	t.Helper()
	v, ok := r.Value(metric+"_count", metrix.Labels{metrix.MeasureSetFieldLabel: "count", "name": name})
	require.True(t, ok, "%s %s", metric, name)
	return v
}

// Use one planner for the job so new thread templates and sparse replies exercise the live transition path.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		set, err := source.Capture()
		require.NoError(t, err)
		require.NoError(t, cycle.CommitCycleSuccess())
		r := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(r, chartengine.PlanOptions{TemplateSet: set})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}

func TestCollector_FailedPoll(t *testing.T) {
	for name, client := range map[string]*mockUnboundClient{
		"connect":                     {connectErr: errors.New("connection failed")},
		"read after partial response": {data: dataExtendedStats, commandErr: errors.New("read failed")},
		"empty":                       {},
		"error response":              {data: []byte("error unknown command")},
		"bad syntax":                  {data: []byte("total.num.queries=1\nmalformed\n")},
		"bad value":                   {data: []byte("total.num.queries=1\nnum.answer.rcode.A=invalid\n")},
		"nonfinite":                   {data: []byte("total.num.queries=1\ntotal.requestlist.avg=Inf\n")},
		"scaled average overflows":    {data: []byte("total.num.queries=1\ntotal.requestlist.avg=1e308\n")},
		"histogram only":              {data: []byte("histogram.0=1\nhistogram.1=2\n")},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, false, client)
			initial := c.ChartTemplateSet()
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Same(t, initial, c.ChartTemplateSet())
			if client.connectErr == nil {
				assert.Equal(t, 2, client.disconnects)
			}
			*client = mockUnboundClient{data: dataCommonStats}
			newPoller(t, c)()
			_, hasExtended := c.MetricStore().Read().MeasureSet("extended", nil)
			assert.False(t, hasExtended)
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &mockUnboundClient{data: dataExtendedStats, onCommand: cancel}
	c := newTestCollector(t, false, client)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, client.disconnects)
}

func TestCollector_ThreadLifecycle(t *testing.T) {
	// A single worker would duplicate the totals. Discover the second one on a subsequent poll.
	single := []byte("thread0.num.queries=7\ntotal.num.queries=7\n")
	client := &mockUnboundClient{data: single}
	c := newTestCollector(t, false, client)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	poll()
	_, ok := c.MetricStore().Read().MeasureSet("thread0", nil)
	require.False(t, ok)

	client.data = dataCommonStats
	first := poll()
	templates := c.ChartTemplateSet()
	var created []string
	for _, action := range first.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			created = append(created, create.ChartID)
		}
	}
	require.NotEmpty(t, created)
	client.data = single
	// A worker missing beyond store retention must keep its charts, with gaps instead of old readings.
	for range 25 {
		for _, action := range poll().Actions {
			require.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}
	r := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Equal(t, 7.0, fieldValue(t, r, "thread0", "num.queries"))
	assert.True(t, math.IsNaN(fieldValue(t, r, "thread1", "num.queries")))
	client.data = dataCommonStats
	var resumed []string
	for _, action := range poll().Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok)
		if slices.Contains(created, update.ChartID) {
			resumed = append(resumed, update.ChartID)
		}
	}
	assert.ElementsMatch(t, created, resumed)
	assert.Same(t, templates, c.ChartTemplateSet())
	r = c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Equal(t, 16.0, fieldValue(t, r, "thread1", "num.queries"))
}

func TestCollector_FailedFirstPollKeepsProbeBaseline(t *testing.T) {
	client := &mockUnboundClient{data: dataLifeCycleCumulative1}
	c := newTestCollector(t, true, client)
	require.NoError(t, c.Check(t.Context()))
	templates := c.ChartTemplateSet()
	client.data = dataLifeCycleCumulative3
	client.commandErr = errors.New("connection dropped")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, client.commandErr)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	client.commandErr = nil
	client.data = dataLifeCycleCumulative2
	newPoller(t, c)()
	assert.Same(t, templates, c.ChartTemplateSet())
	r := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Zero(t, fieldValue(t, r, "total", "recursion.time.avg"))
	_, ok := r.Value("answer_rcode_count", metrix.Labels{metrix.MeasureSetFieldLabel: "count", "name": "nodata"})
	assert.False(t, ok, "a category from a failed reply must not appear")
}

func TestCollector_CategoryNames(t *testing.T) {
	client := &mockUnboundClient{data: dataExtendedStats}
	c := newTestCollector(t, false, client)
	poll := newPoller(t, c)
	// Query types, classes, opcodes and reply codes supply dimension names straight from the remote reply.
	expected := make(map[string]float64)
	for line := range strings.Lines(string(client.data)) {
		key, text, _ := strings.Cut(strings.TrimSpace(line), "=")
		for _, prefix := range []string{"num.query.type.", "num.query.class.", "num.query.opcode.", "num.answer.rcode."} {
			if name, ok := strings.CutPrefix(key, prefix); ok {
				value, err := strconv.ParseFloat(text, 64)
				require.NoError(t, err)
				expected[name] = value
			}
		}
	}
	require.NotEmpty(t, expected)
	got := make(map[string]float64)
	for _, action := range poll().Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, v := range update.Values {
			if _, wanted := expected[v.Name]; wanted {
				assert.False(t, v.IsEmpty)
				got[v.Name] = float64(v.Int64)
			}
		}
	}
	assert.Equal(t, expected, got)
}
