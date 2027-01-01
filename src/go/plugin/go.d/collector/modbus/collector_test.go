// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"io"
	"log"
	"math"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	modbuslib "github.com/simonvetter/modbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func tag(name, table string, address int, valueType string) TagConfig {
	return TagConfig{
		Config: plctag.Config{
			Name: name,
		},
		Table:   table,
		Address: address,
		Type:    valueType,
	}
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(c *Collector)
		wantErr string
	}{
		"valid":                       {change: func(*Collector) {}},
		"serial":                      {change: func(c *Collector) { c.URL = "rtu:///dev/ttyUSB0" }},
		"no scheme":                   {change: func(c *Collector) { c.URL = "127.0.0.1:502" }, wantErr: "'url' must be"},
		"unsupported scheme":          {change: func(c *Collector) { c.URL = "http://127.0.0.1" }, wantErr: "'url' must be"},
		"unit ID":                     {change: func(c *Collector) { c.UnitID = 256 }, wantErr: "'unit_id'"},
		"byte order":                  {change: func(c *Collector) { c.ByteOrder = "ACBD" }, wantErr: "'byte_order'"},
		"parity":                      {change: func(c *Collector) { c.URL, c.Serial.Parity = "rtu:///dev/ttyS0", "mark" }, wantErr: "'serial.parity'"},
		"no tags":                     {change: func(c *Collector) { c.Tags = nil }, wantErr: "no tags"},
		"table":                       {change: func(c *Collector) { c.Tags[0].Table = "holding_register" }, wantErr: "'table'"},
		"type":                        {change: func(c *Collector) { c.Tags[0].Type = "real" }, wantErr: "unknown 'type'"},
		"type of a coil":              {change: func(c *Collector) { c.Tags[0] = tag("run", tableCoil, 1, "int16") }, wantErr: "single bits"},
		"bool without bit":            {change: func(c *Collector) { c.Tags[0].Type = typeBool }, wantErr: "needs 'bit'"},
		"address with a 40001 offset": {change: func(c *Collector) { c.Tags[0].Address = 400001 }, wantErr: "'address'"},
		"value past the last address": {change: func(c *Collector) { c.Tags[0] = tag("x", tableHolding, 65535, "float32") }, wantErr: "'address'"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Tags = []TagConfig{tag("speed", "", 1, "")}
			test.change(c)
			err := c.Init(t.Context())
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestDecode(t *testing.T) {
	const f = 123.456 // 0x42F6E979 as float32
	for order, wire := range map[string][]byte{
		orderABCD: {0x42, 0xF6, 0xE9, 0x79},
		orderCDAB: {0xE9, 0x79, 0x42, 0xF6},
		orderBADC: {0xF6, 0x42, 0x79, 0xE9},
		orderDCBA: {0x79, 0xE9, 0xF6, 0x42},
	} {
		assert.InDelta(t, f, decode(wire, "float32", order), 1e-5, order)
	}
	assert.EqualValues(t, 0x0001_0002_0003_0004, decode([]byte{0, 4, 0, 3, 0, 2, 0, 1}, "uint64", orderCDAB))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFE}, "int16", orderABCD))
	assert.EqualValues(t, -2, decode([]byte{0xFE, 0xFF}, "int16", orderBADC))
	assert.EqualValues(t, 0xFFFE, decode([]byte{0xFF, 0xFE}, "uint16", orderCDAB))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFF, 0xFF, 0xFE}, "int32", orderABCD))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFE}, "int64", orderABCD))
}

func TestPlanBlocks(t *testing.T) {
	type req struct {
		table        string
		start, count int
	}
	many := func(n int) (tags []TagConfig) {
		for i := range n {
			tags = append(tags, tag("t", tableHolding, i, "uint16"))
		}
		return tags
	}
	for name, test := range map[string]struct {
		tags []TagConfig
		want []req
	}{
		"touching addresses, any order": {
			tags: []TagConfig{tag("b", "", 12, "float32"), tag("a", "", 10, "float32")},
			want: []req{{tableHolding, 10, 4}},
		},
		"a gap is never read": {
			tags: []TagConfig{tag("a", "", 10, ""), tag("b", "", 12, "")},
			want: []req{{tableHolding, 10, 1}, {tableHolding, 12, 1}},
		},
		"overlap": {
			tags: []TagConfig{tag("a", "", 10, "uint32"), tag("b", "", 11, "uint16")},
			want: []req{{tableHolding, 10, 2}},
		},
		"tables apart": {
			tags: []TagConfig{tag("a", tableInput, 1, ""), tag("b", tableHolding, 2, ""), tag("c", tableCoil, 3, "")},
			want: []req{{tableCoil, 3, 1}, {tableHolding, 2, 1}, {tableInput, 1, 1}},
		},
		"protocol limit": {
			tags: many(130),
			want: []req{{tableHolding, 0, 125}, {tableHolding, 125, 5}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []req
			for _, blk := range planBlocks(test.tags) {
				got = append(got, req{blk.table, blk.start, blk.count})
			}
			assert.Equal(t, test.want, got)
		})
	}
}

// device is a Modbus TCP server with the registers a test gives it.
type device struct {
	mu       sync.Mutex
	holding  map[uint16]uint16
	coils    map[uint16]bool
	maxRead  uint16
	fail     error
	delay    time.Duration
	requests int
	writes   int
	units    map[uint8]bool

	server *modbuslib.ModbusServer
	addr   string
}

func startDevice(t *testing.T, d *device) *device {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	d.addr = l.Addr().String()
	require.NoError(t, l.Close())
	d.units = make(map[uint8]bool)
	d.start(t)
	t.Cleanup(func() { _ = d.server.Stop() })
	return d
}

func (d *device) start(t *testing.T) {
	t.Helper()
	server, err := modbuslib.NewServer(&modbuslib.ServerConfiguration{
		URL:        "tcp://" + d.addr,
		MaxClients: 1,
		Timeout:    time.Minute,
		Logger:     log.New(io.Discard, "", 0),
	}, d)
	require.NoError(t, err)
	require.NoError(t, server.Start())
	d.server = server
}

func (d *device) request(unit uint8, write bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests++
	d.units[unit] = true
	if write {
		d.writes++
	}
	time.Sleep(d.delay)
	return d.fail
}

func (d *device) HandleHoldingRegisters(req *modbuslib.HoldingRegistersRequest) ([]uint16, error) {
	if err := d.request(req.UnitId, req.IsWrite); err != nil {
		return nil, err
	}
	if d.maxRead > 0 && req.Quantity > d.maxRead {
		return nil, modbuslib.ErrIllegalDataValue
	}
	var out []uint16
	for i := range req.Quantity {
		v, ok := d.holding[req.Addr+i]
		if !ok {
			return nil, modbuslib.ErrIllegalDataAddress
		}
		out = append(out, v)
	}
	return out, nil
}

func (d *device) HandleInputRegisters(req *modbuslib.InputRegistersRequest) ([]uint16, error) {
	return nil, modbuslib.ErrIllegalFunction
}

func (d *device) HandleCoils(req *modbuslib.CoilsRequest) ([]bool, error) {
	if err := d.request(req.UnitId, req.IsWrite); err != nil {
		return nil, err
	}
	var out []bool
	for i := range req.Quantity {
		out = append(out, d.coils[req.Addr+i])
	}
	return out, nil
}

func (d *device) HandleDiscreteInputs(*modbuslib.DiscreteInputsRequest) ([]bool, error) {
	return nil, modbuslib.ErrIllegalFunction
}

func newTestCollector(t *testing.T, d *device, tags ...TagConfig) *Collector {
	t.Helper()
	c := New()
	c.URL = "tcp://" + d.addr
	c.UnitID = 7
	c.Timeout = confopt.Duration(300 * time.Millisecond)
	c.RequestDelay = 0
	c.Tags = tags
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func collect(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	if got[online] == 1 {
		assert.Positive(t, got["poll_duration"])
	}
	delete(got, "poll_duration") // the only value that differs from run to run
	return got
}

const (
	online  = `device_status{device_status="online"}`
	offline = `device_status{device_status="offline"}`
)

func TestCollector_Collect(t *testing.T) {
	bits := math.Float32bits(71.5)
	d := startDevice(t, &device{
		holding: map[uint16]uint16{100: uint16(bits >> 16), 101: uint16(bits), 102: 0xFFF6, 103: 1 << 3},
		coils:   map[uint16]bool{5: true},
	})
	scaled := tag("torque", "", 102, "int16")
	scaled.Scale = 0.1
	fault := tag("fault", "", 103, typeBool)
	fault.Bit = new(3)
	c := newTestCollector(t, d, tag("motor_temperature", "", 100, "float32"), scaled, fault, tag("running", tableCoil, 5, ""))

	require.NoError(t, c.Check(t.Context()))
	want := map[string]float64{
		online: 1, offline: 0,
		"tag_motor_temperature": 71.5, "tag_torque": -1, "tag_fault": 1, "tag_running": 1,
		"tags_read": 4, "tags_failed": 0, "poll_requests": 2,
	}
	assert.Equal(t, want, collect(t, c))
	assert.Equal(t, want, collect(t, c))
	assert.Zero(t, d.writes)
	assert.Equal(t, map[uint8]bool{7: true}, d.units)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{
		RequiredContexts: map[string][]string{"modbus.tag.motor_temperature": {"value"}},
	})
}

func TestCollector_IsolatesAnAddressTheDeviceDoesNotHave(t *testing.T) {
	d := startDevice(t, &device{holding: map[uint16]uint16{0: 10, 1: 11, 3: 13}})
	c := newTestCollector(t, d, tag("a", "", 0, ""), tag("b", "", 1, ""), tag("c", "", 2, ""), tag("d", "", 3, ""))

	require.NoError(t, c.Check(t.Context()))
	got := collect(t, c)
	assert.Equal(t, map[string]float64{
		online: 1, offline: 0, "tag_a": 10, "tag_b": 11, "tag_d": 13,
		"tags_read": 3, "tags_failed": 1, "poll_requests": 3,
	}, got)
}

func TestCollector_LearnsTheRequestSizeOfTheDevice(t *testing.T) {
	d := startDevice(t, &device{holding: map[uint16]uint16{}, maxRead: 10})
	var tags []TagConfig
	for i := range 40 {
		d.holding[uint16(i)] = uint16(i)
		tg := tag("reg", "", i, "")
		tg.Labels = map[string]string{"n": string(rune('A' + i))}
		tags = append(tags, tg)
	}
	c := newTestCollector(t, d, tags...)
	require.NoError(t, c.Check(t.Context()))
	got := collect(t, c)
	assert.EqualValues(t, 40, got["tags_read"])
	assert.EqualValues(t, 4, got["poll_requests"])
}

func TestCollector_Failures(t *testing.T) {
	two := []TagConfig{tag("a", "", 0, ""), tag("b", "", 9, "")}
	regs := map[uint16]uint16{0: 1, 9: 2}

	t.Run("busy device is left alone", func(t *testing.T) {
		d := startDevice(t, &device{holding: regs, fail: modbuslib.ErrServerDeviceBusy})
		c := newTestCollector(t, d, two...)
		assert.Error(t, c.Check(t.Context()))
		d.requests = 0
		got := collect(t, c)
		assert.EqualValues(t, 1, got[online])
		assert.EqualValues(t, 2, got["tags_failed"])
		assert.Equal(t, 1, d.requests)
	})
	t.Run("gateway answers for a dead device", func(t *testing.T) {
		d := startDevice(t, &device{holding: regs, fail: modbuslib.ErrGWTargetFailedToRespond})
		c := newTestCollector(t, d, two...)
		assert.Error(t, c.Check(t.Context()))
		d.requests = 0
		assert.Equal(t, map[string]float64{online: 0, offline: 1}, collect(t, c))
		assert.Equal(t, 1, d.requests)
	})
	t.Run("timeout is not repeated", func(t *testing.T) {
		d := startDevice(t, &device{holding: regs})
		c := newTestCollector(t, d, two...)
		require.NoError(t, c.Check(t.Context()))
		d.mu.Lock()
		d.delay, d.requests = 600*time.Millisecond, 0
		d.mu.Unlock()
		assert.Equal(t, map[string]float64{online: 0, offline: 1}, collect(t, c))
		d.mu.Lock()
		assert.Equal(t, 1, d.requests)
		d.mu.Unlock()
	})
	t.Run("device closes the idle connection", func(t *testing.T) {
		d := startDevice(t, &device{holding: regs})
		c := newTestCollector(t, d, two...)
		require.NoError(t, c.Check(t.Context()))
		require.NoError(t, d.server.Stop())
		d.start(t)
		got := collect(t, c)
		assert.EqualValues(t, 1, got[online])
		assert.EqualValues(t, 2, got["tags_read"])
	})
	t.Run("device goes away and comes back", func(t *testing.T) {
		d := startDevice(t, &device{holding: regs})
		c := newTestCollector(t, d, two...)
		require.NoError(t, c.Check(t.Context()))
		require.NoError(t, d.server.Stop())
		assert.Equal(t, map[string]float64{online: 0, offline: 1}, collect(t, c))
		d.start(t)
		assert.EqualValues(t, 1, collect(t, c)[online])
	})
	t.Run("unreachable at start", func(t *testing.T) {
		c := newTestCollector(t, &device{addr: "127.0.0.1:1"}, two...)
		assert.Error(t, c.Check(t.Context()))
	})
}
