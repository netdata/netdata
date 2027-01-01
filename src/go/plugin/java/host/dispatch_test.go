// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

// The limit is for the host, whatever the jobs of the loaded JVMs say now.
func TestProducerLimitCountsLivingMarkers(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	enroll(h, applicationOf("orders.jar"), LoadNever)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, []string{"orders.jar", "billing.jar"}[i%2])
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	h.refresh(t.Context())
	require.Equal(t, statusDeferred, checkoutRow(t, h).Status)
	check := h.dispatch()
	require.NotNil(t, check)
	require.False(t, check.loads(), "the user learns whether the launch option would work")
	h.settle(check, protocol.Result{
		Status: protocol.Ready,
	}, false)
	row := checkoutRow(t, h)
	assert.Equal(t, statusDeferred, row.Status)
	assert.Equal(t, detailDeferred, row.Detail)
	assert.False(t, mayBeLoaded(t, h, row))
	assert.Equal(t, &JVMs{Waiting: 1}, reg.Collect().JVMs)
	assert.Empty(t, reg.tried)
	h.refresh(t.Context())
	require.Nil(t, h.dispatch(), "the result stays")

	// An exit releases one place, although its marker remains until the next load.
	f.Proc.Remove(fakeproc.PID + 1)
	h.refresh(t.Context())
	assert.Equal(t, statusQueued, checkoutRow(t, h).Status)
	next := h.dispatch()
	require.NotNil(t, next)
	assert.True(t, next.loads())
	assert.Equal(t, f.JVM, next.process)
}

// checkoutRow returns the row of the application that every fake host has.
func checkoutRow(t *testing.T, h *Host) javafunc.Application {
	t.Helper()
	rows := applications(t, h)
	i := slices.IndexFunc(rows, func(row javafunc.Application) bool { return row.PID == fakeproc.PID })
	require.GreaterOrEqual(t, i, 0)
	return rows[i]
}

// A free place would not help an application that can never have the agent. A check that
// did not finish tells nothing about that.
func TestCheckAtTheLimit(t *testing.T) {
	tests := map[string]struct {
		outcome    string
		wantStatus string
		wantDetail string
		want       JVMs
	}{
		"allowed": {
			outcome:    protocol.Ready,
			wantStatus: statusDeferred,
			wantDetail: detailDeferred,
			want:       JVMs{Waiting: 1},
		},
		"refused": {
			outcome:    protocol.Blocked,
			wantStatus: protocol.Blocked,
			wantDetail: detailLimitRefused + "reason",
			want:       JVMs{Refused: 1},
		},
		"not finished": {
			outcome:    protocol.Unknown,
			wantStatus: statusDeferred,
			wantDetail: limitReached + "reason",
			want:       JVMs{Waiting: 1},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			reg := enroll(h, checkout, LoadRuntime)
			for i := range maxProducers {
				p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, "orders.jar")
				f.Mark(p.ID)
				f.Proc.Add(p)
			}
			h.refresh(t.Context())
			h.settle(h.dispatch(), protocol.Result{
				Status: test.outcome,
				Detail: "reason",
			}, false)
			row := checkoutRow(t, h)
			assert.Equal(t, test.wantStatus, row.Status)
			assert.Equal(t, test.wantDetail, row.Detail)
			assert.Equal(t, &test.want, reg.Collect().JVMs)

			// With a free place, the load itself decides.
			f.Proc.Remove(fakeproc.PID + 1)
			h.refresh(t.Context())
			assert.Equal(t, statusQueued, checkoutRow(t, h).Status)
			assert.True(t, h.dispatch().loads())
		})
	}
}

// The queue was filled when there was room for one more JVM.
func TestLimitIsCheckedBeforeEveryLoad(t *testing.T) {
	f, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR))
	h.refresh(t.Context())
	require.Len(t, h.pending, 2)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+2+i, fakehost.Account, fakehost.JAR)
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	require.False(t, h.dispatch().loads())
	require.Equal(t, []string{statusDeferred, statusDeferred}, statuses(applications(t, h)))
}

// The user has chosen the JVMs with the launch option, so the limit is not for them.
func TestLimitDoesNotStopChecks(t *testing.T) {
	f, h := newHost(t)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, "billing.jar")
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	orders := fakeproc.JVM(fakeproc.PID+100, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	enroll(h, checkout, LoadNever)
	reg := enroll(h, orders.Application, LoadStartup)
	h.refresh(t.Context())
	require.Equal(t, []jvm.Process{orders}, h.pending)
	next := h.dispatch()
	require.NotNil(t, next)
	require.Equal(t, orders, next.process)
	require.False(t, next.loads())
	require.Empty(t, reg.ingress.Instances(), "a check admits no exports")
	require.Nil(t, h.dispatch())

	h.settle(next, f.Check(t.Context(), next.request()), false)
	h.refresh(t.Context())
	require.Empty(t, h.pending, "one check for each JVM")
	require.Equal(t, &JVMs{NotLoaded: 1}, reg.Collect().JVMs)
	require.Empty(t, reg.ingress.Instances())
}

// The log has one line for each JVM, however often the JVMs are listed.
func TestLogOfLoadsAndRefusals(t *testing.T) {
	f, h := newHost(t)
	log := recordLog(h)
	add := func(i int, jar string) jvm.Process {
		p := fakeproc.JVM(fakeproc.PID+i, fakehost.Account, jar)
		f.Proc.Add(p)
		return p
	}
	run := func(outcome string) {
		t.Helper()
		next := h.dispatch()
		require.NotNil(t, next)
		if outcome == protocol.Attached {
			f.Load(next.process.ID)
		}
		h.settle(next, protocol.Result{
			Status: outcome,
			Detail: "detail of the helper",
		}, false)
	}
	enroll(h, checkout, LoadRuntime)
	enroll(h, applicationOf("orders.jar"), LoadStartup)
	enroll(h, applicationOf("never.jar"), LoadNever)
	h.refresh(t.Context())
	run(protocol.Attached)
	withOption := add(1, "orders.jar")
	f.Proc.StartAgent(withOption.PID)
	refused := add(2, "checkout.jar")
	f.Load(add(3, "never.jar").ID)
	add(4, "unknown.jar")
	h.refresh(t.Context())
	run(protocol.Blocked)
	for range 3 {
		h.refresh(t.Context())
	}
	require.Equal(t, 1, log.count("checkout@checkout, process 8388608: Netdata has loaded the agent"))
	require.Equal(t, 1, log.count("orders@orders, process 8388609: the application has the agent"))
	require.Equal(t, 1, log.count("checkout@checkout, process 8388610: detail of the helper"))
	require.Equal(t, 3, log.count("process "), "%s", log)

	// The last line about a monitored JVM must not be a refusal.
	f.Proc.StartAgent(refused.PID)
	for range 3 {
		h.refresh(t.Context())
	}
	require.Equal(t, 1, log.count("checkout@checkout, process 8388610: the application has the agent"))
	require.Equal(t, 4, log.count("process "), "%s", log)

	// While the lists fail, nothing is known about new JVMs, and nothing changes for the others.
	f.Proc.Remove(refused.PID)
	f.Proc.Remove(1)
	for range 3 {
		h.refresh(t.Context())
	}
	require.Equal(t, 4, log.count("process "), "%s", log)
	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))

	// An application that keeps failing right after its start would fill the log.
	f.Proc.SetAge(jvm.StartupAge - time.Second)
	f.Proc.StartThread(add(5, "orders.jar").PID, "netdata-stack")
	h.refresh(t.Context())
	require.Equal(t, 4, log.count("process "), "%s", log)
}

// Nobody looks at the table after a restart, so the log tells that the monitoring has ended.
func TestLogOfARestartWithoutTheAgent(t *testing.T) {
	const ended = "monitoring has ended, because the application has restarted without the agent. "
	for name, test := range map[string]struct {
		load Load
		// age is the one of the JVM that comes next.
		age    time.Duration
		change func(f *fakehost.Host, next jvm.Process)
		want   string
	}{
		"without the option": {
			load: LoadStartup, age: agentDelay, want: ended + "The table Java applications in Netdata shows what to do.",
		},
		"the agent can still come": {load: LoadStartup, age: agentDelay - time.Second},
		"with the option": {
			load: LoadStartup, age: agentDelay,
			change: func(f *fakehost.Host, next jvm.Process) { f.Proc.StartAgent(next.PID) },
			want:   "the application has the agent",
		},
		"refused": {
			load: LoadStartup, age: jvm.StartupAge,
			change: func(f *fakehost.Host, next jvm.Process) { f.Proc.StartThread(next.PID, "netdata-stack") },
			want:   ended + protocol.RefusalDetail("STACK"),
		},
		"Netdata loads it again": {load: LoadRuntime, age: agentDelay, want: "Netdata has loaded the agent"},
		"six other JVMs are loaded": {
			load: LoadRuntime, age: agentDelay,
			change: func(f *fakehost.Host, _ jvm.Process) {
				for i := range maxProducers {
					other := fakeproc.JVM(fakeproc.PID+10+i, fakehost.Account, "other.jar")
					f.Proc.Add(other)
					f.Load(other.ID)
				}
			},
			want: ended + "The table Java applications in Netdata shows what to do.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			log := recordLog(h)
			f.Proc.StartAgent(f.JVM.PID)
			enroll(h, checkout, test.load)
			h.refresh(t.Context())
			require.Equal(t, 1, log.count("process "), "%s", log)
			f.Proc.Remove(f.JVM.PID)
			h.refresh(t.Context())
			f.Proc.SetAge(test.age + 10*time.Millisecond) // It starts one tick later.
			next := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
			next.StartTime++
			f.Proc.Add(next)
			if test.change != nil {
				test.change(f, next)
			}
			for range 2 {
				h.refresh(t.Context())
				if load := h.dispatch(); load != nil && load.loads() {
					f.Load(load.process.ID)
					h.settle(load, protocol.Result{Status: protocol.Attached}, false)
				} else if load != nil {
					h.settle(load, h.sys.Check(t.Context(), load.request()), false)
				}
			}
			lines := 1
			if test.want != "" {
				lines++
				require.Equal(t, 1, log.count("process 8388609: "+test.want), "%s", log)
			}
			require.Equal(t, lines, log.count("process "), "%s", log)
		})
	}
}

// Only the next JVM of the application can continue for the one that has exited.
func TestLogOfOneInstanceWithoutTheAgent(t *testing.T) {
	f, h := newHost(t)
	log := recordLog(h)
	f.Proc.SetAge(time.Hour)
	enroll(h, checkout, LoadStartup)
	add := func(i int) int {
		p := fakeproc.JVM(fakeproc.PID+i, fakehost.Account, fakehost.JAR)
		p.StartTime += uint64(i)
		f.Proc.Add(p)
		return p.PID
	}
	list := func() {
		h.refresh(t.Context())
		runChecks(t, h)
		h.refresh(t.Context())
	}
	withAgent := add(1)
	f.Proc.StartAgent(withAgent)
	list()
	f.Proc.Remove(withAgent)
	list()
	require.Zero(t, log.count("monitoring has ended"), "the other instance is older: %s", log)
	add(2)
	list()
	add(3)
	list()
	require.Equal(t, 1, log.count("monitoring has ended"), "%s", log)
	require.Equal(t, 1, log.count("process 8388610: monitoring has ended"), "%s", log)
}

// An instance can be gone for good. A new one that comes much later is no restart of it.
func TestLogAfterTheRemovalOfAnInstance(t *testing.T) {
	const ended = "monitoring has ended"
	for name, test := range map[string]struct {
		// both is set when no instance with the agent is left.
		both bool
		// later is when the next instance starts.
		later time.Duration
		want  int
	}{
		"replaced":                 {later: time.Minute, want: 1},
		"another one much later":   {later: replacementTime + time.Minute},
		"started again much later": {both: true, later: replacementTime + time.Minute, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			log := recordLog(h)
			now := time.Now()
			h.sys.Now = func() time.Time { return now }
			second := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
			f.Proc.Add(second)
			f.Proc.StartAgent(f.JVM.PID)
			f.Proc.StartAgent(second.PID)
			enroll(h, checkout, LoadStartup)
			h.refresh(t.Context())
			f.Proc.Remove(second.PID)
			if test.both {
				f.Proc.Remove(f.JVM.PID)
			}
			h.refresh(t.Context())
			now = now.Add(test.later)
			h.refresh(t.Context())

			next := fakeproc.JVM(fakeproc.PID+2, fakehost.Account, fakehost.JAR)
			next.StartTime++
			f.Proc.Add(next)
			f.Proc.StartThread(next.PID, "netdata-stack")
			f.Proc.SetAge(time.Second)
			h.refresh(t.Context()) // It is too young for the log.
			now = now.Add(time.Minute)
			f.Proc.SetAge(time.Minute)
			h.refresh(t.Context())
			require.Equal(t, test.want, log.count(ended), "%s", log)
			require.Equal(t, 1, log.count(protocol.RefusalDetail("STACK")), "%s", log)
		})
	}
}

// Several instances of an application can run at the same time, during a deployment or
// always. The log must name the one that has replaced a monitored one, and no other.
func TestLogOfInstancesThatRunAtTheSameTime(t *testing.T) {
	const (
		agent    = "netdata-agent"
		refused  = "netdata-stack"
		noOption = ""
	)
	for name, test := range map[string]struct {
		run func(d *deployment)
		// want is the instance that continues without the agent, or 0.
		want int
		// lines is how many the log has.
		lines int
	}{
		"replaced by a refused one that started before": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.start(2, refused)
				d.wait(time.Minute)
				d.exit(1)
			},
			want: 2, lines: 3,
		},
		"replaced by one without the option that started before": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.start(2, noOption)
				d.wait(2 * time.Minute)
				d.exit(1)
			},
			want: 2, lines: 2,
		},
		"another one after a deployment": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.start(2, agent)
				d.wait(time.Minute)
				d.exit(1)
				d.wait(5 * time.Minute)
				d.start(3, refused)
			},
			lines: 3,
		},
		"restart beside an old one without the option": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.start(2, noOption)
				d.wait(time.Hour)
				d.exit(1)
				d.start(3, agent)
			},
			lines: 2,
		},
		"removed beside an old one without the option": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.start(2, noOption)
				d.wait(time.Hour)
				d.exit(1)
			},
			lines: 1,
		},
		"restart beside a new refused one": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.start(2, refused)
				d.wait(time.Minute)
				d.exit(1)
				d.start(3, agent)
			},
			lines: 3,
		},
		"restart without the agent beside a monitored one": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.start(2, agent)
				d.wait(time.Hour)
				d.exit(1)
				d.start(3, refused)
			},
			want: 3, lines: 3,
		},
		"two replaced at the same time": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.start(2, noOption)
				d.wait(20 * time.Second)
				d.start(3, agent)
				d.wait(20 * time.Second)
				d.exit(1)
				d.exit(3)
				d.start(4, agent)
			},
			want: 2, lines: 4,
		},
		"two restarts": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.exit(1)
				d.start(2, agent)
				d.wait(20 * time.Second)
				d.exit(2)
				d.start(3, refused)
				d.wait(time.Minute)
				d.exit(3)
				d.start(4, refused)
			},
			want: 3, lines: 4,
		},
		"running, but not in one list": {
			run: func(d *deployment) {
				d.start(1, agent)
				d.wait(time.Hour)
				d.hide(1, true)
				d.start(2, refused)
				d.wait(time.Minute)
				d.hide(1, false)
			},
			lines: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			f.Proc.Remove(f.JVM.PID)
			begin := time.Now()
			d := &deployment{t: t, f: f, h: h, begin: begin, now: begin}
			h.sys.Now = func() time.Time { return d.now }
			log := recordLog(h)
			enroll(h, checkout, LoadStartup)
			test.run(d)
			d.wait(15 * time.Minute)
			var want int
			if test.want != 0 {
				want = 1
				require.Equal(t, 1, log.count(fmt.Sprintf("process %d: monitoring has ended", fakeproc.PID+test.want)), "%s", log)
			}
			require.Equal(t, want, log.count("monitoring has ended"), "%s", log)
			require.Equal(t, test.lines, log.count("process "), "%s", log)
		})
	}
}

// deployment starts and ends the instances of one application on its own clock.
type deployment struct {
	t          *testing.T
	f          *fakehost.Host
	h          *Host
	begin, now time.Time
}

func (d *deployment) start(instance int, thread string) {
	d.t.Helper()
	p := fakeproc.JVM(fakeproc.PID+instance, fakehost.Account, fakehost.JAR)
	p.StartTime += uint64(d.now.Sub(d.begin)/(10*time.Millisecond)) + uint64(instance)
	d.f.Proc.Add(p)
	if thread != "" {
		d.f.Proc.StartThread(p.PID, thread)
	}
	d.list()
}

func (d *deployment) exit(instance int) {
	d.t.Helper()
	d.f.Proc.Remove(fakeproc.PID + instance)
	d.list()
}

// hide makes the list miss a running instance, or find it again.
func (d *deployment) hide(instance int, hidden bool) {
	d.t.Helper()
	from := filepath.Join(d.f.Proc.Dir, strconv.Itoa(fakeproc.PID+instance), "cgroup")
	to := from + ".hidden"
	if !hidden {
		from, to = to, from
	}
	require.NoError(d.t, os.Rename(from, to))
	d.list()
}

func (d *deployment) wait(duration time.Duration) {
	d.t.Helper()
	for end := d.now.Add(duration); d.now.Before(end); {
		d.now = d.now.Add(min(20*time.Second, end.Sub(d.now)))
		d.list()
	}
}

func (d *deployment) list() {
	d.t.Helper()
	d.f.Proc.SetAge(d.now.Sub(d.begin))
	d.h.refresh(d.t.Context())
	runChecks(d.t, d.h)
}

func runChecks(t *testing.T, h *Host) {
	t.Helper()
	for next := h.dispatch(); next != nil; next = h.dispatch() {
		require.False(t, next.loads())
		h.settle(next, h.sys.Check(t.Context(), next.request()), false)
	}
}

// An application that restarts all the time must not fill the log.
func TestLogOfARestartLoop(t *testing.T) {
	for name, change := range map[string]func(*fakehost.Host, jvm.Process){
		"with the agent": func(f *fakehost.Host, p jvm.Process) { f.Proc.StartAgent(p.PID) },
		"refused":        func(f *fakehost.Host, p jvm.Process) { f.Proc.StartThread(p.PID, "netdata-stack") },
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			log := recordLog(h)
			reg := enroll(h, checkout, LoadStartup)
			last := f.JVM.PID
			for i := range 3 * maxReports {
				f.Proc.Remove(last)
				last = fakeproc.PID + 1 + i
				p := fakeproc.JVM(last, fakehost.Account, fakehost.JAR)
				f.Proc.Add(p)
				change(f, p)
				h.refresh(t.Context())
			}
			require.Equal(t, maxReports, log.count("process "), "%s", log)
			require.Len(t, reg.reported, 1, "only the running one")
		})
	}
}

func TestLogOfAJobThatChangesToNever(t *testing.T) {
	const ended = "checkout@checkout: load is never now, so monitoring has ended."
	f, h := newHost(t)
	log := recordLog(h)
	change := func(from *Registration, load Load) *Registration {
		t.Helper()
		if from != nil {
			from.Withdraw()
		}
		reg, err := h.Register(checkout, load)
		require.NoError(t, err)
		h.refresh(t.Context())
		return reg
	}
	reg := change(nil, LoadNever)
	reg = change(reg, LoadStartup)
	reg = change(reg, LoadNever)
	require.Zero(t, log.count(ended), "it had no agent")

	f.Proc.StartAgent(f.JVM.PID)
	reg = change(reg, LoadStartup)
	reg = change(reg, LoadRuntime)
	require.Zero(t, log.count(ended))
	reg = change(reg, LoadNever)
	require.Equal(t, 1, log.count(ended), "%s", log)
	reg = change(reg, LoadNever)
	require.Equal(t, 1, log.count(ended), "%s", log)

	reg = change(reg, LoadStartup)
	reg.Withdraw()
	f.Proc.Remove(f.JVM.PID)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR))
	h.refresh(t.Context())
	reg = change(nil, LoadNever)
	require.Equal(t, 1, log.count(ended), "no process has the agent any more: %s", log)
	reg.Withdraw()
}

// The helper can give up before a slow application has started the agent.
func TestAgentRunsAfterUnconfirmedLoad(t *testing.T) {
	f, h := newHost(t)
	log := recordLog(h)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	f.Mark(next.process.ID)
	h.settle(next, protocol.Result{
		Status: protocol.Unknown,
		Detail: "detail of the helper",
	}, false)
	require.Equal(t, protocol.Unknown, applications(t, h)[0].Status)

	f.Proc.StartAgent(f.JVM.PID)
	for range 3 {
		h.refresh(t.Context())
	}
	assert.Equal(t, statusWaitingForData, applications(t, h)[0].Status)
	assert.Empty(t, h.pending)
	assert.Equal(t, 1, log.count("checkout@checkout, process 8388608: detail of the helper"), "%s", log)
	assert.Equal(t, 1, log.count("checkout@checkout, process 8388608: Netdata has loaded the agent"), "%s", log)
}

func TestInterruptedCheckIsRepeated(t *testing.T) {
	_, h := newHost(t)
	reg := enroll(h, checkout, LoadStartup)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	row := applications(t, h)[0]
	require.Equal(t, statusChecking, row.Status)
	require.False(t, mayBeLoaded(t, h, row), "a check loads nothing")
	h.refresh(t.Context())
	require.Empty(t, h.pending, "the check is still running")
	h.settle(next, protocol.Result{
		Status: protocol.Unknown,
	}, true)
	require.Empty(t, reg.checked)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
}

func TestRefusedLoadIsNotRepeated(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	require.Empty(t, h.pending)
	require.True(t, reg.ingress.Admitted(fakehost.Instance), "the agent exports before the helper answers")
	h.settle(next, protocol.Result{
		Status: protocol.Blocked,
		Detail: "refused",
	}, false)
	require.False(t, reg.ingress.Admitted(fakehost.Instance))
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Blocked, row.Status)
	assert.Equal(t, "refused", row.Detail)
	assert.False(t, mayBeLoaded(t, h, row))

	// The record ends with the process, so a new one can use the same PID.
	f.Proc.Remove(f.JVM.PID)
	f.JVM.StartTime--
	f.Proc.Add(f.JVM)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
	require.Equal(t, f.JVM.ID, h.pending[0].ID)
	require.Empty(t, reg.tried)
}

func TestLoadWithoutMarkerNeedsRestart(t *testing.T) {
	_, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	// Somebody removed the marker right after the load.
	h.settle(next, protocol.Result{
		Status: protocol.Attached,
	}, false)
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Unknown, row.Status)
	assert.Equal(t, detailPriorLoad, row.Detail)
	assert.True(t, mayBeLoaded(t, h, row))
}

// The helper was stopped, so its answer says nothing about the JVM.
func TestInterruptedLoadIsSettledByItsMarker(t *testing.T) {
	for name, test := range map[string]struct {
		loaded     bool
		unreadable bool
		status     string
		admitted   bool
		pending    int
	}{
		"before the load":   {status: statusQueued, pending: 1},
		"after the load":    {loaded: true, status: statusWaitingForData, admitted: true},
		"unreadable marker": {unreadable: true, status: protocol.Unknown, admitted: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			reg := enroll(h, checkout, LoadRuntime)
			h.refresh(t.Context())
			next := h.dispatch()
			require.NotNil(t, next)
			if test.loaded {
				f.Load(f.JVM.ID)
			}
			if test.unreadable {
				h.sys.MarkerDir = f.Proc.Dir + "/uptime"
			}
			h.settle(next, protocol.Result{
				Status: protocol.Unknown,
			}, true)
			require.Empty(t, reg.tried)
			require.Nil(t, h.current)
			require.Equal(t, []string{test.status}, statuses(applications(t, h)))
			require.Equal(t, test.admitted, reg.ingress.Admitted(fakehost.Instance))
			h.refresh(t.Context())
			require.Len(t, h.pending, test.pending)
		})
	}
}

// Jobs change between the list and the load.
func TestLoadNeedsACurrentJob(t *testing.T) {
	for name, change := range map[string]func(*Host){
		"job ended":       func(h *Host) { delete(h.registrations, checkout) },
		"job never loads": func(h *Host) { enroll(h, checkout, LoadNever) },
		"already tried": func(h *Host) {
			h.registrations[checkout].tried[h.pending[0].ID] = protocol.Result{
				Status: protocol.Blocked,
			}
		},
		"JVM gone": func(h *Host) { delete(h.targets, h.pending[0].ID) },
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
			f.Proc.Add(orders)
			before := enroll(h, checkout, LoadRuntime)
			other := enroll(h, orders.Application, LoadRuntime)
			h.refresh(t.Context())
			require.ElementsMatch(t, []jvm.Process{f.JVM, orders}, h.pending)
			h.pending = []jvm.Process{f.JVM, orders}
			change(h)
			next := h.dispatch()
			require.NotNil(t, next)
			require.Equal(t, orders, next.process)
			require.Same(t, other, next.reg)
			require.Empty(t, before.ingress.Instances())
			require.Nil(t, h.dispatch())
		})
	}
}

func TestUnreadableMarkersStopQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	require.Nil(t, h.dispatch())
	require.Empty(t, h.pending)
	require.Empty(t, reg.tried)
	require.Nil(t, reg.Collect().JVMs)
	_, err := h.Applications()
	require.ErrorContains(t, err, "cannot read the Java load history")
}

// The list fails while the first of two loads is running.
func TestFailedListStopsQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR))
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	first := h.dispatch()
	require.NotNil(t, first)

	f.Proc.Remove(1)
	h.refresh(t.Context())
	h.settle(first, f.Attach(t.Context(), first.request()), false)
	require.Nil(t, h.dispatch())

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.refresh(t.Context())
	require.ElementsMatch(t, []string{statusWaitingForData, statusQueued}, statuses(applications(t, h)))
	second := h.dispatch()
	require.NotNil(t, second)
	require.NotEqual(t, first.process.PID, second.process.PID)
}
