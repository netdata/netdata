// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"bytes"
	"io"
	stdlog "log"
	"math"
	"net"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigValidate(t *testing.T) {
	valid := Config{
		Group:          "g",
		ID:             "a",
		Listen:         "127.0.0.1:7946",
		Peers:          []string{"10.0.0.2", "10.0.0.3:7000", "db.example:7946", "fe80::1", "[fe80::2]:7000"},
		Key:            testKey,
		FailureTimeout: time.Second,
	}
	tests := map[string]struct {
		change  func(*Config)
		wantErr bool
	}{
		"valid":                         {change: func(*Config) {}},
		"advertise":                     {change: func(c *Config) { c.Advertise = "10.0.0.1:7946" }},
		"empty ID":                      {change: func(c *Config) { c.ID = "" }, wantErr: true},
		"listen without port":           {change: func(c *Config) { c.Listen = "127.0.0.1" }, wantErr: true},
		"listen host name":              {change: func(c *Config) { c.Listen = "localhost:7946" }, wantErr: true},
		"listen port zero":              {change: func(c *Config) { c.Listen = "127.0.0.1:0" }, wantErr: true},
		"listen port with leading zero": {change: func(c *Config) { c.Listen = "127.0.0.1:07946" }, wantErr: true},
		"listen port with sign":         {change: func(c *Config) { c.Listen = "127.0.0.1:+7946" }, wantErr: true},
		"peer port with leading zero":   {change: func(c *Config) { c.Peers = []string{"10.0.0.2:07000"} }, wantErr: true},
		"advertise host name":           {change: func(c *Config) { c.Advertise = "host:7946" }, wantErr: true},
		"peer with bad port":            {change: func(c *Config) { c.Peers = []string{"10.0.0.2:x"} }, wantErr: true},
		"empty peer":                    {change: func(c *Config) { c.Peers = []string{""} }, wantErr: true},
		"short key":                     {change: func(c *Config) { c.Key = testKey[:16] }, wantErr: true},
		"no failure timeout":            {change: func(c *Config) { c.FailureTimeout = 0 }, wantErr: true},
		"group name too long for label": {change: func(c *Config) { c.Group = string(bytes.Repeat([]byte{'g'}, 250)) }, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			cfg.Peers = append([]string(nil), valid.Peers...)
			tc.change(&cfg)
			if tc.wantErr {
				assert.Error(t, cfg.Validate())
			} else {
				assert.NoError(t, cfg.Validate())
			}
		})
	}
}

func TestProbeIntervalBoundsFailureDetection(t *testing.T) {
	for _, size := range []int{2, 3, 4, 9, 10, 50} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			cfg := Config{
				Peers:          make([]string, size-1),
				FailureTimeout: 5 * time.Second,
			}
			n := float64(size)
			probe := cfg.probeInterval()
			// Worst case for one member: wait for the next probe, the probe itself, then the suspicion.
			suspicion := time.Duration(suspicionMult * max(1, math.Log10(n)) * float64(probe))
			worst := time.Duration(probeWait(size))*probe + probe + suspicion
			assert.LessOrEqual(t, worst, cfg.FailureTimeout)
			assert.Greater(t, worst, cfg.FailureTimeout*9/10)
		})
	}
}

// Check memberlist's probe schedule in virtual time. A loopback ping can miss its direct ack
// deadline on a busy runner, leaving a gap in the callbacks even when the probe ran on time.
func TestProbeWaitBoundsTheProbeGap(t *testing.T) {
	for _, size := range []int{2, 3, 4} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorders, probe := startProbeGroup(t, size)
				time.Sleep(24 * probe)
				synctest.Wait()

				bound := time.Duration(probeWait(size)) * probe
				for i, r := range recorders {
					r.checkGaps(t, i, size, bound)
				}
			})
		})
	}
}

func startProbeGroup(t *testing.T, size int) ([]probeRecorder, time.Duration) {
	t.Helper()
	// Populate the network before any member starts reading its transport maps.
	var network memberlist.MockNetwork
	transports := make([]*memberlist.MockTransport, size)
	addrs := make([]string, size)
	for i := range addrs {
		transports[i] = network.NewTransport(strconv.Itoa(i))
		ip, port, err := transports[i].FinalAdvertiseAddr("", 0)
		require.NoError(t, err)
		addrs[i] = net.JoinHostPort(ip.String(), strconv.Itoa(port))
	}

	var probe time.Duration
	recorders := make([]probeRecorder, size)
	lists := make([]*memberlist.Memberlist, size)
	for i := range addrs {
		cfg := Config{
			Group:          "g",
			ID:             strconv.Itoa(i),
			Name:           "host-" + strconv.Itoa(i),
			Listen:         addrs[i],
			Peers:          slices.Delete(slices.Clone(addrs), i, i+1),
			Key:            testKey,
			FailureTimeout: testFailureTimeout,
		}
		probe = cfg.probeInterval()
		m, err := New(cfg)
		require.NoError(t, err)
		conf, err := m.memberlistConfig()
		require.NoError(t, err)
		// Only the probe schedule is under test: no delegate of this package takes part.
		conf.Delegate, conf.Events, conf.Alive, conf.Conflict = nil, nil, nil, nil
		conf.Logger = stdlog.New(io.Discard, "", 0)
		conf.Transport = transports[i]
		recorders[i] = make(probeRecorder)
		conf.Ping = recorders[i]
		// MockTransport delivers packets synchronously. Offset the tickers so two
		// members cannot both block sending each other an ack at the same instant.
		if i > 0 {
			time.Sleep(time.Millisecond)
		}
		ml, err := memberlist.Create(conf)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ml.Shutdown() })
		lists[i] = ml
		// Join every earlier member so all views are complete before the first probe.
		if i > 0 {
			joined, err := ml.Join(addrs[:i])
			require.NoError(t, err)
			require.Equal(t, i, joined)
		}
	}
	// Join returns as soon as the peer replies, before it finishes merging the new member.
	synctest.Wait()
	for _, ml := range lists {
		require.Equal(t, size, ml.NumMembers())
	}
	return recorders, probe
}

// Each member probes serially. The test reads its recorder only after synctest.Wait.
type probeRecorder map[string][]time.Time

func (r probeRecorder) AckPayload() []byte { return nil }

func (r probeRecorder) NotifyPingComplete(other *memberlist.Node, _ time.Duration, _ []byte) {
	r[other.Name] = append(r[other.Name], time.Now())
}

func (r probeRecorder) checkGaps(t *testing.T, member, size int, bound time.Duration) {
	t.Helper()
	assert.Len(t, r, size-1)
	for peer := range size {
		if peer == member {
			continue
		}
		times := r[strconv.Itoa(peer)]
		assert.GreaterOrEqualf(t, len(times), 2, "member %d must probe %d at least twice", member, peer)
		for i := 1; i < len(times); i++ {
			assert.LessOrEqualf(t, times[i].Sub(times[i-1]), bound, "member %d probing %d", member, peer)
		}
	}
}
