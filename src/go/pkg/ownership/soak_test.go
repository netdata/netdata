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
// under renewing consumers. Every start is a new provider with no leases and
// a new instance, as after a process restart. Every consumer must renew all
// its units with every new provider, keep its decisions while the provider is
// down, and leave no goroutine behind. Run it from src/go with:
// go test -tags soak -run Soak ./pkg/ownership/
func TestSoakServerRestarts(t *testing.T) {
	const (
		duration         = 60 * time.Second
		consumers        = 4
		unitsPerConsumer = 3
		up               = 2500 * time.Millisecond
		down             = 1500 * time.Millisecond
	)
	baseline := runtime.NumGoroutine()

	key := func(c, u int) string { return fmt.Sprintf("c%d-u%d", c, u) }
	unitID := func(c, u int) string { return fmt.Sprintf("manual:%d-%d", c, u) }
	newProvider := func() *MemoryProvider {
		p := NewMemoryProvider()
		p.SetTiming(3*time.Second, time.Second)
		for c := range consumers {
			p.SetVerdict("dc1", unitID(c, 0), StatusStandby)
		}
		return p
	}
	e := newTestEndpoint(t, newProvider())

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	// Registered after the endpoint's cleanup, so it runs first: the
	// consumers stop before the server does, also when an assertion fails.
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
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
		e.provider = newProvider()
		e.start()
		// A new provider starts with no lease, so a full lease table means
		// that every consumer renewed every unit with it.
		require.Eventually(t, func() bool {
			return len(e.provider.Leases()) == consumers*unitsPerConsumer && allDecided()
		}, up+3*time.Second, 50*time.Millisecond, "restart %d: consumers did not renew", restarts)
		time.Sleep(up)

		e.stop()
		time.Sleep(down)
		require.True(t, allDecided(), "restart %d: decisions changed while the provider was down", restarts)
	}
	cancel()
	wg.Wait()
	t.Logf("%d restarts", restarts)
	assert.GreaterOrEqual(t, restarts, 10)

	// Polled here, not with assert.Eventually, whose condition runs on a
	// goroutine of its own.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), baseline, "goroutines left behind")
}
