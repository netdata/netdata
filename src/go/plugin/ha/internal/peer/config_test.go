// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"bytes"
	"io"
	stdlog "log"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer/peertest"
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

// The gap between two probes of one member, in a running memberlist with this package's configuration, stays within
// probeWait, which the probe interval is derived from.
func TestProbeWaitBoundsTheProbeGap(t *testing.T) {
	const intervals = 24
	for _, size := range []int{2, 3, 4} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			network := peertest.NewNetwork()
			addrs := make([]string, size)
			for i := range addrs {
				addrs[i] = peertest.FreeAddr(t)
			}
			var probe time.Duration
			recorders := make([]*probeRecorder, size)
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
					NewTransport:   network.Transport(addrs[i]),
				}
				probe = cfg.probeInterval()
				m, err := New(cfg)
				require.NoError(t, err)
				conf, err := m.memberlistConfig()
				require.NoError(t, err)
				// Only the probe schedule is under test: no delegate of this package takes part.
				conf.Delegate, conf.Events, conf.Alive, conf.Conflict = nil, nil, nil, nil
				conf.Logger = stdlog.New(io.Discard, "", 0)
				recorders[i] = newProbeRecorder()
				conf.Ping = recorders[i]
				ml, err := memberlist.Create(conf)
				require.NoError(t, err)
				t.Cleanup(func() { _ = ml.Shutdown() })
				lists[i] = ml
				if i > 0 {
					_, err = ml.Join(addrs[:1])
					require.NoError(t, err)
				}
			}
			require.Eventually(t, func() bool {
				return !slices.ContainsFunc(lists, func(ml *memberlist.Memberlist) bool { return ml.NumMembers() != size })
			}, testWait, testPoll)
			for _, r := range recorders {
				r.reset()
			}
			time.Sleep(intervals * probe)

			// The slack absorbs the loopback round trip and scheduling delays. It stays under one interval, so a gap one
			// interval longer than probeWait, the case where a probe interval probes nobody, still fails.
			bound := time.Duration(probeWait(size))*probe + probe*3/4
			for i, r := range recorders {
				gaps := r.maxGaps()
				// memberlist names a node by its member ID.
				var others []string
				for j := range size {
					if j != i {
						others = append(others, strconv.Itoa(j))
					}
				}
				assert.ElementsMatchf(t, others, slices.Collect(maps.Keys(gaps)),
					"member %d: every other member acknowledged at least twice", i)
				for peer, gap := range gaps {
					assert.LessOrEqualf(t, gap, bound, "member %d probed %s after %v (probe interval %v)", i, peer, gap,
						probe)
				}
			}
		})
	}
}

// probeRecorder records when each probe of another member is acknowledged.
type probeRecorder struct {
	mu    sync.Mutex
	times map[string][]time.Time
}

// newProbeRecorder returns a recorder ready for acks: memberlist starts probing as soon as it is created.
func newProbeRecorder() *probeRecorder {
	return &probeRecorder{times: make(map[string][]time.Time)}
}

func (r *probeRecorder) AckPayload() []byte { return nil }

func (r *probeRecorder) NotifyPingComplete(other *memberlist.Node, _ time.Duration, _ []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.times[other.Name] = append(r.times[other.Name], time.Now())
}

// reset drops the acks recorded so far, such as those from before the group formed.
func (r *probeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.times)
}

// maxGaps returns the longest time between two acknowledged probes of each member acknowledged at least twice.
func (r *probeRecorder) maxGaps() map[string]time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	gaps := make(map[string]time.Duration)
	for name, times := range r.times {
		for i := 1; i < len(times); i++ {
			gaps[name] = max(gaps[name], times[i].Sub(times[i-1]))
		}
	}
	return gaps
}
