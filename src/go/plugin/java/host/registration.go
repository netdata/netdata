// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Load says when Netdata may load the agent into the JVMs of an application.
type Load string

const (
	LoadNever Load = "never"
	// LoadStartup loads nothing. The user starts the JVM with a launch option, and
	// Netdata checks first whether the application can have it.
	LoadStartup Load = "startup"
	LoadRuntime Load = "runtime"
)

// LoadSpec has the values for the settings of a job and of the discovery.
type LoadSpec struct{}

func (LoadSpec) Values() []string {
	return []string{string(LoadNever), string(LoadStartup), string(LoadRuntime)}
}
func (LoadSpec) Default() string { return string(LoadNever) }

// collects reports whether the job accepts exports. It needs the receiver then.
func (l Load) collects() bool { return l != LoadNever }

// Registration is the monitoring of one application for one job. Everything that
// must end with the job belongs to it.
type Registration struct {
	host        *Host
	application jvm.Application
	load        Load
	// ctx ends with the registration and stops its running task.
	ctx    context.Context
	cancel context.CancelFunc
	// running counts the running task.
	running sync.WaitGroup

	// tried holds the outcomes of the loads, and checked those of the checks. A JVM is
	// tried once more after a change of the job. A marker outlives the plugin and
	// prevents a second load. The host's tasks and mu guard them.
	tried   map[procfs.ID]protocol.Result
	checked map[procfs.ID]protocol.Result

	// The host's mu guards these.
	ingress *ingest.Store
	// charts has the contexts of the charts of each JVM, by instance.
	charts map[string][]string
	// reported has the last status of each JVM that is in the log.
	reported map[procfs.ID]string
	// lost has the JVMs with the agent that have exited and have no successor yet.
	lost []lostJVM
	// ended names the JVMs whose admission has ended since the last Collect.
	ended []string
}

type lostJVM struct {
	start uint64
	// noticed is when a list has missed it first.
	noticed time.Time
}

// replacementTime is how long a restart of one instance can take while others run. After
// that, the instance was removed. It is the time that the discovery waits, too.
const replacementTime = 10 * time.Minute

// neighborDelay is how long the log waits for a JVM that starts after the exit of another
// one, before it takes one that already ran at that time for the replacement. It is longer
// than agentDelay and the time between two lists.
const neighborDelay = 3 * time.Minute

func newRegistration(h *Host, app jvm.Application, load Load) *Registration {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registration{
		host:        h,
		application: app,
		load:        load,
		ctx:         ctx,
		cancel:      cancel,
		tried:       make(map[procfs.ID]protocol.Result),
		checked:     make(map[procfs.ID]protocol.Result),
		reported:    make(map[procfs.ID]string),
		ingress:     ingest.New(),
	}
}

// Register monitors one application. Except for LoadNever it needs the receiver and
// fails without any effect when that cannot work.
func (h *Host) Register(app jvm.Application, load Load) (*Registration, error) {
	if h.failed() {
		return nil, ErrStopped
	}
	if load.collects() {
		if err := h.joinReceiver(); err != nil {
			h.noteFailure(app, err)
			return nil, err
		}
	}
	reg := newRegistration(h, app, load)
	h.mu.Lock()
	taken := h.registrations[app] != nil
	ends := !taken && !load.collects() && h.monitored[app] &&
		slices.ContainsFunc(h.replicas[app], func(t *target) bool { return t.agent.Running })
	if !taken {
		h.registrations[app] = reg
		delete(h.failures, app)
		delete(h.monitored, app)
	}
	h.mu.Unlock()
	if taken {
		if load.collects() {
			h.leaveReceiver()
		}
		return nil, fmt.Errorf("another job already monitors %s", app.JobName())
	}
	if ends {
		h.log.Infof("%s: load is never now, so monitoring has ended. The agent stays in the running application "+
			"until it restarts", app.JobName())
	}
	h.requestList()
	return reg, nil
}

// failure is why a job has not started.
type failure struct {
	cause error
	at    time.Time
}

// noteFailure remembers why a job has not started, so that the Function can tell.
func (h *Host) noteFailure(app jvm.Application, cause error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures[app] = failure{cause: cause, at: h.sys.Now()}
}

// recentFailure returns nil for a job that nobody has tried to start lately. The caller
// holds mu.
func (h *Host) recentFailure(app jvm.Application, now time.Time) error {
	// A job is tried again every minute, unless its user has changed that.
	if last, ok := h.failures[app]; ok && now.Sub(last.at) < 2*time.Minute {
		return last.cause
	}
	return nil
}

// Wait returns nil when ctx ends and ErrStopped when the host part ends first.
func (reg *Registration) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-reg.host.stopped:
		return ErrStopped
	}
}

// Export is what one JVM has reported since the last cycle.
type Export struct {
	ingest.Application
	// JVM names the JVM in its charts, see labelJVMs. No other running JVM has this name.
	JVM string
	// Service is the running systemd service. It is empty outside a service, and Account
	// names the owner of the process instead.
	Service string
	Account string
}

// Sample is what one job publishes per cycle.
type Sample struct {
	// Exports has the JVMs with new data. A JVM that no list contains yet has to wait for
	// its name.
	Exports []Export
	// Ended names the JVMs whose monitoring has ended since the last cycle. One
	// that is monitored again starts anew.
	Ended []string
	// JVMs is nil while the JVMs of the host are not known, and for LoadNever.
	JVMs *JVMs
}

// Collect takes the exports since the last call.
func (reg *Registration) Collect() Sample {
	h := reg.host
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.sys.Now()
	sample := Sample{
		Ended: reg.ended,
	}
	reg.ended = nil
	if h.listErr == nil && reg.load.collects() {
		sample.JVMs = new(JVMs)
		exports := reg.exports(now)
		for _, t := range h.replicas[reg.application] {
			sample.JVMs.count(h.assess(t).withExport(exports[t.ID.String()]), reg.load)
		}
	}
	named := make(map[string]*target)
	var unnamed []string
	for _, instance := range reg.ingress.Instances() {
		id, _ := procfs.ParseID(instance)
		if t := h.targets[id]; t != nil && t.Application == reg.application {
			named[instance] = t
		} else {
			unnamed = append(unnamed, instance)
		}
	}
	for _, app := range reg.ingress.Collect(now, SourceMaxAge, unnamed...) {
		t := named[app.Instance]
		sample.Exports = append(sample.Exports, Export{
			Application: app,
			JVM:         t.label,
			Service:     t.RunningUnit,
			Account:     t.Application.Account,
		})
	}
	return sample
}

// SetCharts tells the Function which charts the JVMs have, as contexts by instance.
func (reg *Registration) SetCharts(contexts map[string][]string) {
	reg.host.mu.Lock()
	defer reg.host.mu.Unlock()
	reg.charts = contexts
}

// exports describes what the admitted JVMs report, by instance. The caller holds mu.
func (reg *Registration) exports(now time.Time) map[string]ingest.Application {
	exports := make(map[string]ingest.Application)
	for _, app := range reg.ingress.Snapshot(now, SourceMaxAge) {
		exports[app.Instance] = app
	}
	return exports
}

// Withdraw stops a load or check for this job and refuses further exports before it
// returns. Other jobs continue, and the host part keeps listing the JVMs.
func (reg *Registration) Withdraw() {
	h := reg.host
	reg.cancel()
	h.mu.Lock()
	// From here on nothing can be admitted or loaded for this job.
	delete(h.registrations, reg.application)
	if slices.Contains(slices.Collect(maps.Values(reg.reported)), protocol.Attached) {
		h.monitored[reg.application] = true
	}
	for _, instance := range reg.ingress.Instances() {
		reg.revoke(instance)
	}
	h.mu.Unlock()
	reg.running.Wait()
	if reg.load.collects() {
		h.leaveReceiver()
	}
}

// forgetRemoved drops the instances that nobody has replaced. When no other one has the
// agent, the application is just not running, however long. The caller holds mu.
func (reg *Registration) forgetRemoved(now time.Time) {
	if !slices.Contains(slices.Collect(maps.Values(reg.reported)), protocol.Attached) {
		return
	}
	reg.lost = slices.DeleteFunc(reg.lost, func(lost lostJVM) bool { return now.Sub(lost.noticed) > replacementTime })
}

// succeeds reports whether a JVM continues for one that had the agent and has exited.
// Each JVM does so for one other at most. The caller holds mu.
func (reg *Registration) succeeds(t *target, now time.Time) bool {
	if t.successor {
		return false
	}
	last := -1
	for i, lost := range reg.lost {
		// An older one can still have another successor, which started before this one.
		if lost.precedes(t, now) && (last < 0 || lost.start > reg.lost[last].start) {
			last = i
		}
	}
	if last < 0 {
		return false
	}
	reg.lost = slices.Delete(reg.lost, last, last+1)
	t.successor = true
	return true
}

// precedes reports whether t can have replaced this JVM. In a deployment without a
// pause, both run for a while. An instance that has been there for long is only a neighbor.
func (lost lostJVM) precedes(t *target, now time.Time) bool {
	if t.StartTime <= lost.start {
		return false
	}
	if !t.listed.Before(lost.noticed) {
		return true
	}
	started := now.Add(-t.Age)
	return lost.noticed.Sub(started) < replacementTime && now.Sub(lost.noticed) >= neighborDelay
}

// revoke refuses further exports of a JVM. The caller holds mu.
func (reg *Registration) revoke(instance string) {
	if reg.ingress.Admitted(instance) {
		reg.ingress.Remove(instance)
		reg.ended = append(reg.ended, instance)
	}
}
