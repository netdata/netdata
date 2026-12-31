// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

const (
	alice uint32 = 1001 + iota
	mallory
)

// clock is the time of a test, and the uptime of its host.
type clock struct{ now time.Time }

func (c *clock) advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestApplications() (*Applications, *clock) {
	c := &clock{
		now: time.Unix(1_800_000_000, 0),
	}
	return NewApplications(func() time.Time { return c.now }), c
}

// java returns a JVM of an application in the service shop.
func java(account uint32, name string, age time.Duration) jvm.Process {
	const uptime = 1000 * time.Hour
	return jvm.Process{
		ID: procfs.ID{
			PID:       42,
			StartTime: uint64((uptime - age) / (10 * time.Millisecond)),
		},
		UID: account,
		Application: jvm.Application{
			Name:    name,
			Service: "shop",
		},
		Age:         age,
		Monitorable: true,
	}
}

// never is what a pipeline without settings says about every application.
func never(string) string { return "never" }

// names returns the applications that have a target.
func names(t *testing.T, a *Applications) []string {
	t.Helper()
	targets, listed := a.targets(never)
	require.True(t, listed)
	names := []string{}
	for _, tgt := range targets {
		names = append(names, tgt.(*target).Application)
	}
	slices.Sort(names)
	return names
}

// pendingChange reports whether pipelines were told to take the targets.
func pendingChange(changes <-chan struct{}) bool {
	select {
	case <-changes:
		return true
	default:
		return false
	}
}

func TestTargetDescribesOnlyTheApplication(t *testing.T) {
	a, _ := newTestApplications()
	p := java(alice, "orders", time.Hour)
	p.PID, p.GID, p.JAR, p.Eligible = 1, 2, "orders-1.4.jar", true
	a.Listed([]jvm.Process{p}, nil)
	targets, _ := a.targets(never)
	require.Len(t, targets, 1)
	first := targets[0].(*target)
	assert.Equal(t, "orders@shop", first.Name)
	assert.Equal(t, "orders", first.Application)
	assert.Equal(t, "shop", first.Service)
	assert.Empty(t, first.Account)
	assert.Equal(t, "orders@shop", first.TUID())

	// Everything else about the JVMs changes.
	p.PID, p.StartTime, p.UID, p.GID, p.JAR = 5, p.StartTime+1, mallory, 6, "orders-1.5.jar"
	p.Age, p.Eligible, p.Reason = 0, false, jvm.ReasonStarting
	a.Listed([]jvm.Process{p, java(alice, "orders", time.Hour)}, nil)
	targets, _ = a.targets(never)
	require.Equal(t, []uint64{first.Hash()}, hashes(targets))
}

func TestTargetsOfApplicationsDiffer(t *testing.T) {
	seen := make(map[uint64]jvm.Application)
	for _, app := range []jvm.Application{
		{Name: "orders", Service: "shop"},
		{Name: "orders", Account: "shop"},
		{Name: "orders", Account: "shop2"},
		{Name: "shop", Service: "orders"},
		{Name: "orders2", Service: "shop"},
		{Name: "orders", Service: "shop2"},
		{Name: "a.b", Service: "shop"},
		{Name: "a_b", Service: "shop"},
	} {
		tgt := newTarget(app)
		require.NotContains(t, seen, tgt.Hash())
		seen[tgt.Hash()] = app
		again := newTarget(app)
		require.Equal(t, tgt.Hash(), again.Hash())
	}
}

func TestWhichJVMsGetATarget(t *testing.T) {
	refused := java(alice, "refused", time.Hour)
	refused.Reason = "Existing instrumentation or OpenTelemetry configuration"
	unmonitorable := java(alice, "root", time.Hour)
	unmonitorable.Monitorable = false
	listed := []jvm.Process{
		java(alice, "young", minAge-10*time.Millisecond),
		unmonitorable,
		java(alice, "old", minAge),
		refused,
	}
	given := slices.Clone(listed)
	a, _ := newTestApplications()
	a.Listed(listed, nil)
	require.Equal(t, []string{"old", "refused"}, names(t, a))
	require.Equal(t, given, listed, "the host part still uses its list")
	require.Equal(t, []string{"young"}, waiting(a))
}

// After a reboot, the charts would lack the first minute.
func TestJVMWithTheAgentGetsATargetAtOnce(t *testing.T) {
	young, tool := java(alice, "orders", time.Second), java(alice, "tool", 2*time.Second)
	young.PID++
	withAgent := map[procfs.ID]bool{young.ID: true}
	a, _ := newTestApplications()
	require.Equal(t, minAge-2*time.Second, a.Listed([]jvm.Process{tool, young}, withAgent))
	require.Equal(t, []string{"orders"}, names(t, a))
	require.Equal(t, []string{"tool"}, waiting(a), "the others still wait")
	require.Zero(t, a.Listed([]jvm.Process{young}, withAgent))

	// The limit of an account stays.
	a, _ = newTestApplications()
	var flood []jvm.Process
	withAgent = make(map[procfs.ID]bool)
	for i := range maxPerAccount + 1 {
		p := java(alice, fmt.Sprintf("fake%d", i), time.Second)
		p.PID += i
		flood = append(flood, p)
		withAgent[p.ID] = true
	}
	a.Listed(flood, withAgent)
	require.Len(t, names(t, a), maxPerAccount)
	require.Len(t, a.waiting, 1)
}

func TestListedAsksForTheNextList(t *testing.T) {
	old := java(alice, "old", time.Hour)
	tests := map[string]struct {
		listed []jvm.Process
		want   time.Duration
	}{
		"nothing":               {},
		"only old applications": {listed: []jvm.Process{old}},
		"young application":     {listed: []jvm.Process{old, java(alice, "orders", minAge-20*time.Second)}, want: 20 * time.Second},
		"the oldest JVM counts": {
			listed: []jvm.Process{java(alice, "orders", time.Second), java(alice, "orders", minAge-5*time.Second)},
			want:   5 * time.Second,
		},
		"the next application counts": {
			listed: []jvm.Process{java(alice, "orders", time.Second), java(alice, "billing", minAge-5*time.Second)},
			want:   5 * time.Second,
		},
		"young JVM of an old application": {listed: []jvm.Process{old, java(alice, "old", time.Second)}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a, _ := newTestApplications()
			require.Equal(t, test.want, a.Listed(test.listed, nil))
		})
	}
}

func waiting(a *Applications) []string {
	var names []string
	for app := range a.waiting {
		names = append(names, app.Name)
	}
	slices.Sort(names)
	return names
}

func TestKnownApplicationIgnoresTheAgeOfItsJVMs(t *testing.T) {
	a, c := newTestApplications()
	a.Listed([]jvm.Process{java(alice, "orders", minAge)}, nil)
	for range 30 {
		c.advance(time.Minute)
		a.Listed([]jvm.Process{java(alice, "orders", time.Second)}, nil)
		require.Equal(t, []string{"orders"}, names(t, a))
	}
	require.Empty(t, a.waiting)
}

func TestTargetOutlivesTheLastJVM(t *testing.T) {
	running := []jvm.Process{java(alice, "orders", time.Hour)}
	tests := map[string]struct {
		// pause is between the last list with a JVM and the first without one.
		pause time.Duration
		gone  time.Duration
		want  bool
	}{
		"just before the end":          {gone: expiry - 1, want: true},
		"at the end":                   {gone: expiry},
		"no lists before":              {pause: time.Hour, gone: expiry - 1, want: true},
		"no lists before, at the end":  {pause: time.Hour, gone: expiry},
		"first list without it, later": {pause: time.Hour, want: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a, c := newTestApplications()
			a.Listed(running, nil)
			c.advance(test.pause)
			a.Listed(nil, nil)
			c.advance(test.gone)
			a.Listed(nil, nil)
			require.Equal(t, test.want, len(names(t, a)) == 1)
		})
	}

	t.Run("a return starts the time anew", func(t *testing.T) {
		a, c := newTestApplications()
		a.Listed(running, nil)
		for range 3 {
			a.Listed(nil, nil)
			c.advance(expiry - 1)
			a.Listed([]jvm.Process{java(alice, "orders", 0)}, nil)
		}
		a.Listed(nil, nil)
		require.Equal(t, []string{"orders"}, names(t, a))
	})
}

func TestLimitPerAccount(t *testing.T) {
	flood := func(prefix string, count int, age time.Duration) []jvm.Process {
		var processes []jvm.Process
		for i := range count {
			processes = append(processes, java(mallory, fmt.Sprintf("%s%d", prefix, i), age))
		}
		return processes
	}
	countOf := func(a *Applications, account uint32) (n int) {
		for known := range maps.Values(a.known) {
			if known.account == account {
				n++
			}
		}
		return n
	}

	t.Run("exact", func(t *testing.T) {
		a, _ := newTestApplications()
		a.Listed(flood("fake", maxPerAccount, time.Hour), nil)
		require.Len(t, a.known, maxPerAccount)
		require.Empty(t, a.waiting)
		a.Listed(append(flood("fake", maxPerAccount, time.Hour), java(mallory, "more", time.Hour)), nil)
		require.Len(t, a.known, maxPerAccount)
		require.Equal(t, []string{"more"}, waiting(a))
	})
	t.Run("other accounts keep their places", func(t *testing.T) {
		a, c := newTestApplications()
		orders := java(alice, "orders", minAge)
		a.Listed(append(flood("fake", 500, time.Hour), orders), nil)
		require.Contains(t, names(t, a), "orders")
		require.Equal(t, maxPerAccount, countOf(a, mallory))
		// New names every time neither push out others nor add up.
		for i := range 30 {
			c.advance(time.Minute)
			a.Listed(append(flood(fmt.Sprintf("fake%d-", i), 500, time.Hour), orders), nil)
			require.LessOrEqual(t, countOf(a, mallory), maxPerAccount)
			require.LessOrEqual(t, len(a.waiting), 500)
		}
		require.Contains(t, names(t, a), "orders")
	})
	t.Run("known applications keep their places", func(t *testing.T) {
		a, c := newTestApplications()
		a.Listed([]jvm.Process{java(mallory, "orders", minAge)}, nil)
		c.advance(time.Minute)
		older := flood("fake", 200, 2*time.Hour)
		a.Listed(append(older, java(mallory, "orders", 2*minAge)), nil)
		require.Contains(t, names(t, a), "orders")
		c.advance(time.Minute)
		a.Listed(older, nil)
		require.Contains(t, names(t, a), "orders", "also while they are gone")
	})
	t.Run("an expired application makes room at once", func(t *testing.T) {
		a, c := newTestApplications()
		a.Listed(append(flood("fake", maxPerAccount, time.Hour), java(mallory, "last", minAge)), nil)
		rest := append(flood("fake", maxPerAccount-1, time.Hour), java(mallory, "last", 2*minAge))
		a.Listed(rest, nil)
		require.NotContains(t, names(t, a), "last")
		c.advance(expiry)
		a.Listed(rest, nil)
		require.Contains(t, names(t, a), "last")
		require.Len(t, a.known, maxPerAccount)
		require.Empty(t, a.waiting)
	})
	t.Run("the oldest JVMs come first", func(t *testing.T) {
		a, _ := newTestApplications()
		a.Listed(append(flood("fake", 200, time.Hour), java(mallory, "orders", 2*time.Hour)), nil)
		require.Contains(t, names(t, a), "orders")
	})
	t.Run("an application of two accounts", func(t *testing.T) {
		// Jobs of cron all run in one service.
		a, _ := newTestApplications()
		full := append(flood("fake", maxPerAccount, 3*time.Hour), java(mallory, "backup", 2*time.Hour))
		a.Listed(append(full, java(alice, "backup", 0)), nil)
		require.Equal(t, accountLimit, a.waiting[java(alice, "backup", 0).Application].kind)
		a.Listed(append(full, java(alice, "backup", time.Hour)), nil)
		require.Contains(t, names(t, a), "backup")
		require.Empty(t, a.waiting)
		require.Equal(t, 1, countOf(a, alice))
	})
	t.Run("logged once per account", func(t *testing.T) {
		a, _ := newTestApplications()
		var log strings.Builder
		a.log = logger.NewWithWriter(&log)
		a.Listed(flood("fake", maxPerAccount, time.Hour), nil)
		require.Empty(t, log.String())
		for range 3 {
			a.Listed(flood("fake", maxPerAccount+20, time.Hour), nil)
		}
		require.Equal(t, 1, strings.Count(log.String(), "level=warn"), log.String())
		require.Contains(t, log.String(), fmt.Sprintf("the ID %d ", mallory))
		require.NotContains(t, log.String(), "fake", "the account chooses the names")
	})
}

func TestOneTargetPerJobName(t *testing.T) {
	a, c := newTestApplications()
	first, second := java(alice, "a.b", 2*time.Hour), java(mallory, "a_b", time.Hour)
	a.Listed([]jvm.Process{second, first}, nil)
	require.Equal(t, []string{"a.b"}, names(t, a))
	require.Equal(t, obstacle{
		kind:   nameTaken,
		holder: first.Application,
	}, a.waiting[second.Application])

	a.Listed([]jvm.Process{second}, nil)
	require.Equal(t, []string{"a.b"}, names(t, a))
	c.advance(expiry)
	a.Listed([]jvm.Process{second}, nil)
	require.Equal(t, []string{"a_b"}, names(t, a))
	a.Listed([]jvm.Process{second, first}, nil)
	require.Equal(t, []string{"a_b"}, names(t, a), "the known one keeps the name")
}

func TestPipelinesLearnOnlyAboutChanges(t *testing.T) {
	a, c := newTestApplications()
	_, listed := a.targets(never)
	require.False(t, listed)
	first, leave := a.follow()
	second, leaveSecond := a.follow()
	defer leaveSecond()
	require.False(t, pendingChange(first))

	a.Listed(nil, nil)
	require.True(t, pendingChange(first), "an empty first list, too, because the jobs of a restart may be left")
	require.True(t, pendingChange(second))
	_, listed = a.targets(never)
	require.True(t, listed)
	a.Listed(nil, nil)
	require.False(t, pendingChange(first))

	orders := []jvm.Process{java(alice, "orders", minAge)}
	a.Listed(orders, nil)
	require.True(t, pendingChange(first))
	a.Listed([]jvm.Process{java(alice, "orders", 0), java(alice, "young", 0)}, nil)
	require.False(t, pendingChange(first))

	leave()
	a.Listed(nil, nil)
	c.advance(expiry)
	a.Listed(nil, nil)
	require.False(t, pendingChange(first))
	require.True(t, pendingChange(second), "an unread signal does not block the list")
	require.Len(t, a.pipelines, 1)
}
