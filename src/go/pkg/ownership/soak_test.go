// SPDX-License-Identifier: GPL-3.0-or-later

//go:build soak

package ownership

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSoakServerRestarts restarts the provider repeatedly for about a minute
// under renewing consumers. Every consumer must reconnect after every
// restart, keep its decisions while the provider is down, and leave no
// goroutine behind. Run it with: go test -tags soak -run Soak ./pkg/ownership/
func TestSoakServerRestarts(t *testing.T) {
	const (
		duration         = 60 * time.Second
		consumers        = 4
		unitsPerConsumer = 3
		up               = 2500 * time.Millisecond
		down             = 1500 * time.Millisecond
	)
	baseline := runtime.NumGoroutine()

	provider := NewMemoryProvider()
	provider.SetTiming(3*time.Second, time.Second)
	e := newTestEndpoint(t, provider)

	key := func(c, u int) string { return fmt.Sprintf("c%d-u%d", c, u) }
	unitID := func(c, u int) string { return fmt.Sprintf("manual:%d-%d", c, u) }
	for c := range consumers {
		provider.SetVerdict("dc1", unitID(c, 0), StatusStandby)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	cs := make([]*Consumer, consumers)
	for i := range cs {
		c, err := NewConsumer(ConsumerConfig{RunDir: e.runDir, AuthToken: testToken, Name: "go.d", Log: mutedLogger()})
		require.NoError(t, err)
		for u := range unitsPerConsumer {
			c.Set(key(i, u), testUnit(unitID(i, u)))
		}
		cs[i] = c
		wg.Go(func() { c.Run(ctx) })
	}

	want := func(c, u int) Decision {
		if u == 0 {
			return Decision{Collect: false, Answer: StatusStandby}
		}
		return Decision{Collect: true, Answer: StatusOwned}
	}
	allDecided := func() bool {
		for i, c := range cs {
			for u := range unitsPerConsumer {
				if d, _ := c.Decision(key(i, u)); d != want(i, u) {
					return false
				}
			}
		}
		return true
	}

	restarts := 0
	for start := time.Now(); time.Since(start) < duration; restarts++ {
		e.start()
		callsAtStart := provider.Calls()
		require.Eventually(t, func() bool {
			return len(provider.Leases()) == consumers*unitsPerConsumer && provider.Calls() >= callsAtStart+consumers
		}, up+3*time.Second, 50*time.Millisecond, "restart %d: consumers did not renew", restarts)
		require.True(t, allDecided(), "restart %d: decisions", restarts)
		time.Sleep(up)

		e.stop()
		time.Sleep(down)
		require.True(t, allDecided(), "restart %d: decisions changed while the provider was down", restarts)
	}
	cancel()
	wg.Wait()
	t.Logf("%d restarts, %d calls", restarts, provider.Calls())
	assert.GreaterOrEqual(t, restarts, 10)

	// Polled here, not with assert.Eventually, whose condition runs on a
	// goroutine of its own.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), baseline, "goroutines left behind")
}
