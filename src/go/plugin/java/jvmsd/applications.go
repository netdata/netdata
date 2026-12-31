// SPDX-License-Identifier: GPL-3.0-or-later

// Package jvmsd offers the Java applications of this host to the service discovery,
// which creates one job for each of them.
package jvmsd

import (
	"cmp"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

const (
	// minAge keeps the short-lived tools of a build server from getting jobs.
	minAge = time.Minute
	// expiry is longer than the pause of a deployment, which must not delete the job
	// with its charts.
	expiry = 10 * time.Minute
	// maxPerAccount keeps an account from filling the host with jobs. Any account can
	// start processes that look like Java applications.
	maxPerAccount = 100
	// creation is how long a new target can take to become a job.
	creation = 10 * time.Second
)

// Applications decides which applications have a target. There is one for the whole
// plugin, because pipelines come and go with every change of their settings, and none
// of that may shorten the life of a target.
type Applications struct {
	log *logger.Logger
	now func() time.Time

	mu sync.Mutex
	// listed is set after the first list.
	listed bool
	// known applications have a target.
	known map[jvm.Application]*application
	// waiting applications have none for now. Each list replaces them.
	waiting map[jvm.Application]obstacle
	// limited accounts have reached the limit since the start of the plugin.
	limited map[uint32]bool
	// pipelines receive a signal after every change of the known applications.
	pipelines map[chan struct{}]struct{}
	// followed is when the newest pipeline came. It creates all jobs anew.
	followed time.Time
}

// application is one that has a target.
type application struct {
	target target
	// account is charged for the target.
	account uint32
	since   time.Time
	// goneSince is the time of the first list without a JVM of the application.
	goneSince time.Time
}

// obstacle is the reason why an application has no target yet.
type obstacle struct {
	kind obstacleKind
	// holder is the application that has the job name.
	holder jvm.Application
}

type obstacleKind int

const (
	tooYoung obstacleKind = iota + 1
	accountLimit
	nameTaken
)

func NewApplications(now func() time.Time) *Applications {
	return &Applications{
		log:       logger.New().With(slog.String("component", "java discovery")),
		now:       now,
		known:     make(map[jvm.Application]*application),
		limited:   make(map[uint32]bool),
		pipelines: make(map[chan struct{}]struct{}),
	}
}

// Listed updates the targets from a complete list of the JVMs. It returns the time
// until the next application is old enough for a target, or 0. A JVM that runs with the
// agent is none of the tools that the age is for.
func (a *Applications) Listed(processes []jvm.Process, withAgent map[procfs.ID]bool) time.Duration {
	processes = slices.DeleteFunc(slices.Clone(processes), func(p jvm.Process) bool { return !p.Monitorable })
	// After a restart of the plugin, the applications that have run longest come first.
	slices.SortFunc(processes, func(p, q jvm.Process) int {
		return cmp.Or(cmp.Compare(p.StartTime, q.StartTime), cmp.Compare(p.PID, q.PID))
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	changed := a.expire(processes)
	changed = a.admit(processes, withAgent) || changed || !a.listed
	a.listed = true
	if changed {
		for pipeline := range a.pipelines {
			select {
			case pipeline <- struct{}{}:
			default:
			}
		}
	}
	return a.nextAge(processes, withAgent)
}

// nextAge returns the time until the oldest of the applications that are too young
// has the age for a target.
func (a *Applications) nextAge(processes []jvm.Process, withAgent map[procfs.ID]bool) time.Duration {
	for _, p := range processes {
		// The oldest one comes first. The age is 0 when it is not known.
		if a.waiting[p.Application].kind == tooYoung && !withAgent[p.ID] {
			return minAge - p.Age
		}
	}
	return 0
}

// expire forgets the applications that have been gone for too long. The time
// counts from the first list without them, so a time without lists never does.
func (a *Applications) expire(processes []jvm.Process) (changed bool) {
	now := a.now()
	running := make(map[jvm.Application]bool)
	for _, p := range processes {
		running[p.Application] = true
	}
	for app, known := range a.known {
		switch {
		case running[app]:
			known.goneSince = time.Time{}
		case known.goneSince.IsZero():
			known.goneSince = now
		case now.Sub(known.goneSince) >= expiry:
			delete(a.known, app)
			changed = true
		}
	}
	return changed
}

// admit gives targets to new applications, and notes why others get none.
func (a *Applications) admit(processes []jvm.Process, withAgent map[procfs.ID]bool) (changed bool) {
	used := make(map[uint32]int)
	names := make(map[string]jvm.Application)
	for app, known := range a.known {
		used[known.account]++
		names[known.target.Name] = app
	}
	a.waiting = make(map[jvm.Application]obstacle)
	for _, p := range processes {
		app := p.Application
		if a.known[app] != nil {
			continue
		}
		name := app.JobName()
		holder, taken := names[name]
		switch {
		case p.Age < minAge && !withAgent[p.ID]:
			// An older JVM of the application came before, and its obstacle remains.
			if _, ok := a.waiting[app]; !ok {
				a.waiting[app] = obstacle{
					kind: tooYoung,
				}
			}
		case taken:
			a.waiting[app] = obstacle{
				kind:   nameTaken,
				holder: holder,
			}
		case used[p.UID] >= maxPerAccount:
			a.waiting[app] = obstacle{
				kind: accountLimit,
			}
			a.logLimit(p.UID)
		default:
			a.known[app] = &application{
				target:  newTarget(app),
				account: p.UID,
				since:   a.now(),
			}
			delete(a.waiting, app)
			used[p.UID]++
			names[name] = app
			changed = true
		}
	}
	return changed
}

// logLimit reports each account once, because the account decides how often it
// reaches the limit.
func (a *Applications) logLimit(account uint32) {
	if a.limited[account] {
		return
	}
	a.limited[account] = true
	a.log.Warningf("the account with the ID %d runs more than %d Java applications, the others get no job",
		account, maxPerAccount)
}

// targets returns one target for each known application, with the load that the
// settings of the pipeline give it. It reports false before the first list, when no
// targets mean nothing.
func (a *Applications) targets(loadOf func(application string) string) ([]model.Target, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	targets := make([]model.Target, 0, len(a.known))
	for _, known := range a.known {
		// A rule can change a target, and each pipeline has its own.
		t := known.target
		t.Load = loadOf(t.Application)
		targets = append(targets, &t)
	}
	return targets, a.listed
}

// follow returns a channel with one signal after every change of the targets.
func (a *Applications) follow() (changes <-chan struct{}, leave func()) {
	pipeline := make(chan struct{}, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pipelines[pipeline] = struct{}{}
	a.followed = a.now()
	return pipeline, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.pipelines, pipeline)
	}
}
