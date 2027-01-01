// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"testing"
	"time"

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

func tag(name, address, typeName string) TagConfig {
	return TagConfig{
		Config: plctag.Config{
			Name: name,
		},
		Address: address,
		Type:    typeName,
	}
}

func TestTagConfig_Parse(t *testing.T) {
	for input, want := range map[TagConfigKey]struct {
		addr    address
		typ     string
		wantErr string
	}{
		{"DB10.DBD4", "REAL"}:    {addr: address{areaDB, 10, 4, -1, 4}, typ: "real"},
		{"db10.dbx2.7", ""}:      {addr: address{areaDB, 10, 2, 7, 1}, typ: "bool"},
		{"DB1.DBW0", ""}:         {addr: address{areaDB, 1, 0, -1, 2}, typ: "word"},
		{"DB1.DBB8", "lreal"}:    {addr: address{areaDB, 1, 8, -1, 1}, typ: "lreal"},
		{"MW20", "int"}:          {addr: address{areaMerker, 0, 20, -1, 2}, typ: "int"},
		{"M0.1", ""}:             {addr: address{areaMerker, 0, 0, 1, 1}, typ: "bool"},
		{"E0.0", ""}:             {addr: address{areaInput, 0, 0, 0, 1}, typ: "bool"},
		{"IB3", ""}:              {addr: address{areaInput, 0, 3, -1, 1}, typ: "byte"},
		{"AD4", "dint"}:          {addr: address{areaOutput, 0, 4, -1, 4}, typ: "dint"},
		{"QW2", ""}:              {addr: address{areaOutput, 0, 2, -1, 2}, typ: "word"},
		{"DB10.4", ""}:           {wantErr: "expected an address"},
		{"DB0.DBW0", ""}:         {wantErr: "data block number"},
		{"DB1.DBX0", ""}:         {wantErr: "bit address"},
		{"DB1.DBW0.1", ""}:       {wantErr: "bit address"},
		{"DB1.DBX0.8", ""}:       {wantErr: "between 0 and 7"},
		{"M5", ""}:               {wantErr: "bit address"},
		{"DB1.DBW0", "real"}:     {wantErr: "4 bytes"},
		{"DB1.DBW0", "bool"}:     {wantErr: "bit address"},
		{"DB1.DBX0.0", "byte"}:   {wantErr: "bit address"},
		{"DB1.DBD0", "float"}:    {wantErr: "unknown 'type'"},
		{"DB1.DBD65534", "real"}: {wantErr: "after the last byte"},
	} {
		t.Run(input.address+" "+input.typ, func(t *testing.T) {
			addr, typ, err := tag("x", input.address, input.typ).parse()
			if want.wantErr != "" {
				require.ErrorContains(t, err, want.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want.addr, addr)
			assert.Equal(t, want.typ, typ)
		})
	}
}

type TagConfigKey struct{ address, typ string }

func TestDecode(t *testing.T) {
	assert.EqualValues(t, 1, decode([]byte{0b100}, "bool", 2))
	assert.EqualValues(t, 0, decode([]byte{0b100}, "bool", 1))
	assert.EqualValues(t, -2, decode([]byte{0xFE}, "sint", -1))
	assert.EqualValues(t, 254, decode([]byte{0xFE}, "usint", -1))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFE}, "int", -1))
	assert.EqualValues(t, 65534, decode([]byte{0xFF, 0xFE}, "word", -1))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFF, 0xFF, 0xFE}, "dint", -1))
	assert.EqualValues(t, 71.5, decode(binary.BigEndian.AppendUint32(nil, math.Float32bits(71.5)), "real", -1))
	assert.EqualValues(t, 71.5, decode(binary.BigEndian.AppendUint64(nil, math.Float64bits(71.5)), "lreal", -1))
	assert.EqualValues(t, -2, decode([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFE}, "lint", -1))
}

func TestPlanBlocks(t *testing.T) {
	plan := func(tags ...TagConfig) (out []string) {
		blocks, err := planBlocks(tags)
		require.NoError(t, err)
		for _, b := range blocks {
			out = append(out, b.String())
		}
		return out
	}
	assert.Equal(t, []string{"DB1 bytes 0-7"}, plan(tag("b", "DB1.DBD4", ""), tag("a", "DB1.DBW0", "")), "a small gap")
	assert.Equal(t, []string{"DB1 bytes 0-1", "DB1 bytes 100-103"}, plan(tag("a", "DB1.DBW0", ""), tag("b", "DB1.DBD100", "")), "a large gap")
	assert.Equal(t, []string{"DB1 bytes 0-1", "DB2 bytes 0-1", "inputs bytes 0-0"},
		plan(tag("c", "I0.0", ""), tag("b", "DB2.DBW0", ""), tag("a", "DB1.DBW0", "")))
	var many []TagConfig
	for i := range 100 {
		many = append(many, tag("x", "DB1.DBD"+itoa(i*4), "real"))
	}
	assert.Equal(t, []string{"DB1 bytes 0-219", "DB1 bytes 220-399"}, plan(many...))
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(c *Collector)
		wantErr string
	}{
		"valid":       {change: func(*Collector) {}},
		"no address":  {change: func(c *Collector) { c.Address = "" }, wantErr: "'address' is not set"},
		"rack":        {change: func(c *Collector) { c.Rack = 8 }, wantErr: "'rack'"},
		"slot":        {change: func(c *Collector) { c.Slot = 32 }, wantErr: "'slot'"},
		"timeout":     {change: func(c *Collector) { c.Timeout = 0 }, wantErr: "'timeout'"},
		"tag address": {change: func(c *Collector) { c.Tags[0].Address = "40001" }, wantErr: "invalid 'address'"},
		"no tags":     {change: func(c *Collector) { c.Tags = nil }, wantErr: "no tags"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Tags = []TagConfig{tag("speed", "DB1.DBW0", "")}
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

// plc speaks enough of the S7 protocol to answer the library: connection setup, Read Var and the CPU status.
type plc struct {
	addr string

	mu       sync.Mutex
	db       []byte // DB1
	stopped  bool
	noStatus bool
	silent   bool
	conns    []net.Conn
	reads    int
	other    int // any function that is not a read
}

func startPLC(t *testing.T, p *plc) *plc {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p.addr = l.Addr().String()
	t.Cleanup(func() {
		_ = l.Close()
		p.dropConnections()
	})
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, conn)
			p.mu.Unlock()
			go p.serve(conn)
		}
	}()
	return p
}

func (p *plc) dropConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.conns {
		_ = conn.Close()
	}
	p.conns = nil
}

func (p *plc) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for {
		head := make([]byte, 4)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		body := make([]byte, int(binary.BigEndian.Uint16(head[2:]))-4)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		if reply := p.reply(body); reply != nil {
			out := binary.BigEndian.AppendUint16([]byte{3, 0}, uint16(len(reply)+4))
			if _, err := conn.Write(append(out, reply...)); err != nil {
				return
			}
		}
	}
}

func (p *plc) reply(b []byte) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()

	if b[1] == 0xE0 { // connection request
		r := append([]byte(nil), b...)
		r[1] = 0xD0
		return r
	}
	s7 := b[3:]
	ref := s7[4:6]
	ack := func(param, data []byte) []byte {
		r := []byte{2, 0xF0, 0x80, 0x32, 3, 0, 0, ref[0], ref[1]}
		r = binary.BigEndian.AppendUint16(r, uint16(len(param)))
		r = binary.BigEndian.AppendUint16(r, uint16(len(data)))
		r = append(r, 0, 0)
		return append(append(r, param...), data...)
	}

	switch {
	case s7[1] == 1 && s7[10] == 0xF0: // setup communication
		return ack([]byte{0xF0, 0, 0, 1, 0, 1, 0, 240}, nil)
	case p.silent:
		return nil
	case s7[1] == 7: // user data: read the CPU status
		r := make([]byte, 60)
		copy(r, []byte{2, 0xF0, 0x80, 0x32, 7, 0, 0, ref[0], ref[1], 0, 12, 0, 40})
		if p.noStatus {
			binary.BigEndian.PutUint16(r[23:], 0x8104)
			return r
		}
		r[40] = 8
		if p.stopped {
			r[40] = 4
		}
		return r
	case s7[10] == 4: // Read Var
		p.reads++
		item := s7[12:]
		size := int(binary.BigEndian.Uint16(item[4:]))
		db := int(binary.BigEndian.Uint16(item[6:]))
		start := (int(item[9])<<16 | int(item[10])<<8 | int(item[11])) >> 3
		if db != 1 || item[8] != 0x84 || start+size > len(p.db) {
			return ack([]byte{4, 1}, []byte{0x05, 0, 0, 0})
		}
		data := binary.BigEndian.AppendUint16([]byte{0xFF, 4}, uint16(size*8))
		return ack([]byte{4, 1}, append(data, p.db[start:start+size]...))
	}
	p.other++
	return ack([]byte{s7[10], 1}, nil)
}

func newTestCollector(t *testing.T, addr string, tags ...TagConfig) *Collector {
	t.Helper()
	c := New()
	c.Address = addr
	c.Timeout = confopt.Duration(300 * time.Millisecond)
	c.RequestDelay = 0
	c.Tags = tags
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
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
	running = `cpu_status{cpu_status="running"}`
	stopped = `cpu_status{cpu_status="stopped"}`
)

func testDB() []byte {
	db := binary.BigEndian.AppendUint32(nil, math.Float32bits(71.5)) // 0
	db = append(db, 0xFF, 0xFE, 0b1000, 0)                           // 4, 6
	return binary.BigEndian.AppendUint32(db, 70000)                  // 8
}

func TestCollector_Collect(t *testing.T) {
	p := startPLC(t, &plc{db: testDB()})
	c := newTestCollector(t, p.addr,
		tag("oil_temperature", "DB1.DBD0", "real"), tag("torque", "DB1.DBW4", "int"),
		tag("fault", "DB1.DBX6.3", ""), tag("parts", "DB1.DBD8", "udint"))
	require.NoError(t, c.Check(t.Context()))

	want := map[string]float64{
		online: 1, offline: 0, running: 1, stopped: 0,
		"tag_oil_temperature": 71.5, "tag_torque": -2, "tag_fault": 1, "tag_parts": 70000,
		"tags_read": 4, "tags_failed": 0, "poll_requests": 2,
	}
	assert.Equal(t, want, collect(t, c))

	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	want[running], want[stopped] = 0, 1
	assert.Equal(t, want, collect(t, c), "a stopped CPU still answers")
	assert.Zero(t, p.other, "only reads were sent")
}

func TestCollector_WrongAddressAndNoCPUStatus(t *testing.T) {
	p := startPLC(t, &plc{db: testDB(), noStatus: true})
	c := newTestCollector(t, p.addr, tag("a", "DB1.DBD0", "real"), tag("b", "DB1.DBD20", "real"), tag("c", "DB2.DBW0", ""))
	require.NoError(t, c.Check(t.Context()))
	got := collect(t, c)
	assert.Equal(t, map[string]float64{
		online: 1, offline: 0, "tag_a": 71.5, "tags_read": 1, "tags_failed": 2, "poll_requests": 3,
	}, got)
}

func TestCollector_ConnectionFailures(t *testing.T) {
	p := startPLC(t, &plc{db: testDB()})
	c := newTestCollector(t, p.addr, tag("a", "DB1.DBD0", "real"))
	require.NoError(t, c.Check(t.Context()))

	p.dropConnections()
	got := collect(t, c)
	assert.EqualValues(t, 1, got[online], "a connection closed between two polls goes unnoticed")
	assert.EqualValues(t, 71.5, got["tag_a"])

	p.mu.Lock()
	p.silent = true
	p.mu.Unlock()
	assert.Equal(t, map[string]float64{online: 0, offline: 1}, collect(t, c))

	p.mu.Lock()
	p.silent = false
	p.mu.Unlock()
	assert.EqualValues(t, 1, collect(t, c)[online])

	c = newTestCollector(t, "127.0.0.1:1", tag("a", "DB1.DBD0", "real"))
	assert.ErrorContains(t, c.Check(t.Context()), "connect")
}
