// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipgate

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// counter is a holder wake that counts its calls.
type counter struct{ n atomic.Int32 }

func (c *counter) wake()      { c.n.Add(1) }
func (c *counter) count() int { return int(c.n.Load()) }

func runGate(t *testing.T, gate *Gate) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); gate.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestGateHolderSharesTheConsumer(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	var wakes counter
	run.Hold("sd:snmp:net", unit("net"), wakes.wake)
	wait(run, "job", unit("net"))

	keys, collecting := consumer.state()
	assert.Equal(t, []string{"job", "sd:snmp:net"}, keys)
	assert.Equal(t, map[string]bool{"job": false, "sd:snmp:net": false}, collecting)

	collect, registered := run.Granted("sd:snmp:net")
	assert.Equal(t, [2]bool{false, true}, [2]bool{collect, registered})
	consumer.set("manual:net", true)
	collect, registered = run.Granted("sd:snmp:net")
	assert.Equal(t, [2]bool{true, true}, [2]bool{collect, registered})

	run.Installed("sd:snmp:net")
	_, collecting = consumer.state()
	assert.True(t, collecting["sd:snmp:net"])
	run.Stopped("sd:snmp:net")
	_, collecting = consumer.state()
	assert.False(t, collecting["sd:snmp:net"])

	run.Release("sd:snmp:net")
	keys, _ = consumer.state()
	assert.Equal(t, []string{"job"}, keys, "releasing the holder keeps the job's registration")
}

func TestGateHolderChangesRouteToTheHolderOnly(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	checker := &recordingChecker{}
	run.Bind(checker)
	var wakes counter
	run.Hold("sd:snmp:net", unit("net"), wakes.wake)
	wait(run, "job", unit("net"))
	consumer.set("manual:net", false)

	var notified []string
	unsubscribe := gate.SubscribeDependencies(func(_, name string) { notified = append(notified, name) })
	defer unsubscribe()

	gate.OnChange("sd:snmp:net")
	gate.OnChange("job")
	assert.Equal(t, []string{"job"}, notified, "a holder key is not a job dependency")
	assert.Zero(t, wakes.count(), "the consumer's callback never runs the holder's wake")

	runGate(t, gate)
	require.Eventually(t, func() bool { return wakes.count() == 1 && checker.count("job") == 1 },
		5*time.Second, time.Millisecond)
	assert.Zero(t, checker.count("sd:snmp:net"), "a holder key never gets a job check")
}

func TestGateInstalledHolderOnStandbyIsWoken(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	run := gate.NewRun()
	var wakes counter
	run.Hold("sd:snmp:net", unit("net"), wakes.wake)
	consumer.set("manual:net", false)
	runGate(t, gate)

	run.Installed("sd:snmp:net")
	require.Eventually(t, func() bool { return wakes.count() == 1 }, 5*time.Second, time.Millisecond,
		"a runtime installed on a unit that does not collect wakes its holder")
}

func TestGateHolderAcrossRuns(t *testing.T) {
	tests := map[string]struct {
		holdAgain bool
		wantKeys  []string
		wantWakes [2]int // wakes of the old and the new run's holder after a change
	}{
		"held again by the next run": {
			holdAgain: true,
			wantKeys:  []string{"sd:snmp:net"},
			wantWakes: [2]int{0, 1},
		},
		"not held again": {
			wantKeys:  nil,
			wantWakes: [2]int{0, 0},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			gate, consumer, clock := newTestGate(t)
			var oldWakes, newWakes counter
			gate.NewRun().Hold("sd:snmp:net", unit("net"), oldWakes.wake)

			run := gate.NewRun()
			if tc.holdAgain {
				run.Hold("sd:snmp:net", unit("net"), newWakes.wake)
			}
			gate.OnChange("sd:snmp:net")
			gate.drain(context.Background())
			assert.Equal(t, tc.wantWakes, [2]int{oldWakes.count(), newWakes.count()})

			clock.advance(DormantClaimGrace)
			gate.expire()
			keys, _ := consumer.state()
			assert.Equal(t, tc.wantKeys, keys)

			gate.OnChange("sd:snmp:net")
			var notified []string
			unsubscribe := gate.SubscribeDependencies(func(_, name string) { notified = append(notified, name) })
			gate.OnChange("sd:snmp:net")
			unsubscribe()
			if tc.holdAgain {
				assert.Empty(t, notified)
			} else {
				assert.Equal(t, []string{"sd:snmp:net"}, notified, "an expired holder key is no longer reserved")
			}
		})
	}
}

func TestGateRetiredRunCannotHold(t *testing.T) {
	gate, consumer, _ := newTestGate(t)
	old := gate.NewRun()
	gate.NewRun()
	old.Hold("sd:snmp:net", unit("net"), func() {})
	keys, _ := consumer.state()
	assert.Empty(t, keys)
}
