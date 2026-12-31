// SPDX-License-Identifier: GPL-3.0-or-later

// Package host owns what exists once per host, whatever the jobs say: the list of
// JVMs, the receiver, the queue of agent loads and checks with their limit and the data of
// the applications Function. It serves one registration per monitored application
// and knows no charts.
package host

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/peercred"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// SourceMaxAge is how long after its export a JVM still counts as reporting.
const SourceMaxAge = 5 * time.Second

// ErrStopped reports that the host part ended without a request. Only a new
// process starts it again.
var ErrStopped = errors.New("Java monitoring has stopped after an internal error, restart Netdata")

// System is what the host part uses of the operating system.
type System struct {
	ProcDir   string
	MarkerDir string
	// UnitDir has the units that the user has added or changed.
	UnitDir string
	Now     func() time.Time
	// Interval is the longest time between two lists. It also separates two attempts to
	// open a failed receiver.
	Interval time.Duration
	// LookInterval separates two looks for changes, and two lists that nobody has
	// requested.
	LookInterval time.Duration
	// ListPause separates two lists in any case.
	ListPause time.Duration
	Listen    func(network, address string) (net.Listener, error)
	// NewPeerLookup fails when the kernel cannot name the owner of a connection.
	NewPeerLookup func() (peercred.Lookup, error)
	// Attach loads the agent into one JVM.
	Attach func(context.Context, protocol.Request) protocol.Result
	// Check tells whether the application of a JVM can start with the launch option, or
	// whether the agent can be loaded into the running JVM. It loads nothing.
	Check func(context.Context, protocol.Request) protocol.Result
}

// LocalSystem is the host that the plugin runs on.
func LocalSystem() System {
	return System{
		ProcDir:       procfs.Root,
		MarkerDir:     marker.Dir,
		UnitDir:       unitDir,
		Now:           time.Now,
		Interval:      time.Minute,
		LookInterval:  5 * time.Second,
		ListPause:     time.Second,
		Listen:        listenReserved,
		NewPeerLookup: peercred.New,
		Attach:        attachWithHelper,
		Check:         checkWithHelper,
	}
}

// Discovery offers one job for each application. The host part calls it, never the
// other way round.
type Discovery interface {
	// Listed takes every complete list, and the JVMs of it that run with the agent. No JVM
	// is loaded before it returns. It returns the time until an application is old
	// enough for a job, or 0.
	Listed(processes []jvm.Process, withAgent map[procfs.ID]bool) time.Duration
	// WhyNoJob tells why an application has no running job, and what to do about it.
	// The holder is another application whose running job has the same name, if any.
	WhyNoJob(app, holder jvm.Application) string
}

// errNotListed is the state before the first list.
var errNotListed = errors.New("Java applications are not listed yet, try again in a moment")

// Host is a process service. Jobs can register before Run starts and after its
// requested end, but then no JVMs are listed. After any other end, Register and
// Applications return ErrStopped.
//
// Take the locks in the order of their fields.
type Host struct {
	log       *logger.Logger
	sys       System
	discovery Discovery
	// listNow requests a list before the next one is due.
	listNow chan struct{}
	// stopped is closed when Run ends without a request.
	stopped chan struct{}
	// queued announces a new queue.
	queued chan struct{}

	// receiving lets only one job at a time open or close the receiver. Opening
	// takes seconds on a host that drops local connections.
	receiving sync.Mutex
	receiver  *receiver
	// openErr is the result of the last attempt to open the receiver for a job.
	openErr  error
	openings atomic.Uint64

	// tasks keeps a list from missing a load that starts or ends meanwhile. It
	// guards the queue. The attempts change only while tasks and mu are held.
	tasks   sync.Mutex
	pending []jvm.Process

	// Admission, removal, new observations and the displayed state share one
	// commit boundary. mu guards everything below. Nothing slow happens under it.
	mu            sync.Mutex
	registrations map[jvm.Application]*Registration
	targets       map[procfs.ID]*target
	replicas      map[jvm.Application][]*target
	// shared has the systemd units that run JVMs of several applications.
	shared map[string]bool
	// current is the running task, if any.
	current *task
	// full is set while Netdata has loaded the agent into as many JVMs as allowed.
	full bool
	// listErr is the reason why targets are not up to date.
	listErr error
	// receiverErr is the reason why the open receiver has stopped.
	receiverErr error
	// crowded has the time of the last connection of an account that found no room.
	crowded map[uint32]time.Time
	// failures has the last failed start of the job of an application.
	failures map[jvm.Application]failure
	// monitored has the applications whose last job has ended while they had the agent.
	monitored map[jvm.Application]bool
	// adopted has the JVMs that proved their agent since the last list began.
	adopted map[procfs.ID]struct{}
	// unproven delays accounts whose process has no agent, although it exports.
	unproven map[uint32]pause

	// decoding has a place for each export that is decoded at the same time.
	decoding chan struct{}
}

func New(sys System, discovery Discovery) *Host {
	return &Host{
		log:       logger.New().With("component", "java host"),
		sys:       sys,
		discovery: discovery,
		listNow:   make(chan struct{}, 1),
		stopped:   make(chan struct{}),
		queued:    make(chan struct{}, 1),

		registrations: make(map[jvm.Application]*Registration),
		listErr:       errNotListed,
		crowded:       make(map[uint32]time.Time),
		failures:      make(map[jvm.Application]failure),
		monitored:     make(map[jvm.Application]bool),
		adopted:       make(map[procfs.ID]struct{}),
		unproven:      make(map[uint32]pause),
		decoding:      make(chan struct{}, maxDecoding),
	}
}

// Run lists the JVMs until ctx ends.
func (h *Host) Run(ctx context.Context) {
	defer func() {
		// The framework recovers from a panic, but never calls Run again.
		if ctx.Err() == nil {
			close(h.stopped)
		}
	}()
	for ctx.Err() == nil {
		begin, seen := time.Now(), h.look()
		due := h.refresh(ctx)
		h.waitForList(ctx, begin, seen, due)
	}
}

// look returns what makes a new list necessary when it changes: the Java processes, and
// the files that add the launch option to services.
func (h *Host) look() []string {
	seen := optionFiles(h.sys.UnitDir)
	for _, pid := range jvm.PIDs(h.sys.ProcDir) {
		seen = append(seen, strconv.Itoa(pid))
	}
	return seen
}

// waitForList returns when the next list is due: after a request, when a look differs
// from the one before the last list, or when that list is due to change by itself.
// Lists take less than a tenth of the time, also when applications start all the time.
func (h *Host) waitForList(ctx context.Context, begin time.Time, seen []string, due time.Duration) {
	// Any account can start and end Java processes.
	rest := 9 * time.Since(begin)
	next := time.After(max(due, h.sys.LookInterval, rest))
	looks := time.NewTicker(max(h.sys.LookInterval, rest))
	defer looks.Stop()
	select {
	case <-ctx.Done():
		return
	case <-time.After(max(h.sys.ListPause, rest)):
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.listNow:
			return
		case <-next:
			return
		case <-looks.C:
			if !slices.Equal(seen, h.look()) {
				return
			}
		}
	}
}

// requestList asks for a list as soon as possible.
func (h *Host) requestList() { signal(h.listNow) }

// signal leaves one message in a channel with room for one.
func signal(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// failed reports whether Run has ended without a request.
func (h *Host) failed() bool {
	select {
	case <-h.stopped:
		return true
	default:
		return false
	}
}
