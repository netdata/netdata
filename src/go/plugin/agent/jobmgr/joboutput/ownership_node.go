// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

// Node rule: within one plugin, every job whose node GUID is known from its
// configuration (a configured vnode, or the node a shared job's collector
// declares) has the same unit and the same sharing as the other jobs of that
// node. The job that claims a node first keeps it; a later job that breaks
// the rule is not admitted.

// nodeSharing is how a job shares the node it writes.
type nodeSharing struct {
	shared bool
	unit   string // unit ID of a shared job
	group  string
}

// vnodeOwnership is what a configured vnode decides about the ownership of
// the jobs that report into it.
type vnodeOwnership struct {
	nodeSharing
	node string // canonical GUID; empty when the vnode has no valid GUID
}

func vnodeOwnershipOf(snapshot jobruntime.VnodeSnapshot) vnodeOwnership {
	if snapshot.Vnode == nil {
		return vnodeOwnership{}
	}
	return vnodeOwnershipFrom(snapshot.Vnode.Name, snapshot.Vnode.GUID, snapshot.HA)
}

// vnodeConfigOwnership is the ownership a vnode configuration decides; its
// node is the identity GUID, the GUID the resolved vnode carries.
func vnodeConfigOwnership(config *vnodes.Config) vnodeOwnership {
	return vnodeOwnershipFrom(config.Name, config.IdentityGUID(), config.HA)
}

func vnodeOwnershipFrom(name, guid string, ha *ownershipunit.Option) vnodeOwnership {
	vnode := ownershipunit.Vnode{
		Name:   name,
		GUID:   guid,
		Option: ha,
	}
	if unit, shared, err := vnode.Unit(); err == nil && shared {
		return vnodeOwnership{
			nodeSharing: nodeSharing{
				shared: true,
				unit:   unit.ID,
				group:  unit.Group,
			},
			node: unit.Node,
		}
	}
	return vnodeOwnership{
		node: vnode.Node(),
	}
}

// rebuilds reports whether jobs built with o must be built again for now:
// either side is shared and the sharing, the unit or the node differs. A
// vnode that is not shared on either side keeps the live GUID path.
func (o vnodeOwnership) rebuilds(now vnodeOwnership) bool {
	return (o.shared || now.shared) && o != now
}

// reshared reports whether a job built with this holding must be built again
// for the vnode ownership now: its vnode changed how its jobs are shared.
func (h *nodeHolding) reshared(now vnodeOwnership) bool {
	return h != nil && h.vnode != "" && h.pin.rebuilds(now)
}

// nodeHolding is the node a job writes, as the node rule sees it.
type nodeHolding struct {
	label string // "module:job"
	// vnode is the configured vnode the job reports into. Its node and
	// sharing are read from the vnode authority at check time, since an edit
	// of a vnode without ha moves its jobs to the new GUID without a rebuild;
	// pin is what they were when the job was built.
	vnode string
	pin   vnodeOwnership
	// node and sharing of a shared job that does not report into a vnode.
	node    string
	sharing nodeSharing
}

// holdingOf returns the node holding of a constructed job: every job that
// reports into a vnode, and a shared job whose collector declares its node.
// Other jobs hold no node.
func holdingOf(config confgroup.Config, unit *ownershipunit.Unit, vnode vnodeOwnership) *nodeHolding {
	if name := config.Vnode(); name != "" {
		return &nodeHolding{
			label: config.Module() + ":" + config.Name(),
			vnode: name,
			pin:   vnode,
		}
	}
	if unit == nil || unit.Node == "" {
		return nil
	}
	return &nodeHolding{
		label: config.Module() + ":" + config.Name(),
		node:  unit.Node,
		sharing: nodeSharing{
			shared: true,
			unit:   unit.ID,
			group:  unit.Group,
		},
	}
}

// waitingHolding returns the node holding of a shared job that waits for
// ownership, from its configuration and unit: the unit of a vnode job is the
// vnode's.
func waitingHolding(config confgroup.Config, unit ownershipunit.Unit) *nodeHolding {
	var vnode vnodeOwnership
	if config.Vnode() != "" {
		vnode = vnodeOwnership{
			nodeSharing: nodeSharing{
				shared: true,
				unit:   unit.ID,
				group:  unit.Group,
			},
			node: unit.Node,
		}
	}
	return holdingOf(config, &unit, vnode)
}

// nodeIndex holds the node of every held claim of one run that carries one.
// The claim's commit hook is its only writer for jobs (prepareOwnershipClaim):
// it moves the index from the record's node to the claim's node.
//
// The index also keeps the current ownership of every vnode its jobs report
// into, keyed by the vnode's current node, so a check reads only the jobs of
// one node. The vnode route updates it in the apply of the commit that
// changes or removes the vnode. Every change is made in the apply of a transaction that
// holds the job graph claim, and every check runs under that claim, so
// checks never see the vnode authority and the index disagree.
//
// A vnode job keeps writing the vnode it last followed until its rebuild
// commits when an edit reshares the vnode (pinVnodeLookup). The index keeps
// such a job under the vnode's ownership before the edit as well (stale),
// from the commit that reshared the vnode until the claim's commit hook sets
// or drops its holding, or a vnode commit makes it current again. So a node's
// entries are its declared holdings, the jobs of the vnodes currently on it,
// and the jobs that still write it from an old vnode ownership. A job of an
// unshared vnode applies an edit at its next collection, which the index does
// not wait for; when the reshare comes before the job applied that edit, the
// job keeps writing the GUID it last applied, which the index does not list.
//
// epoch counts the writes that change what an ownership decision reads: a
// holding set, changed or dropped, and a vnode whose ownership changed. A decision records it when it
// reads, and its commit is refused when it moved since (ownershipEpoch).
type nodeIndex struct {
	epoch atomic.Uint64 // written under mu

	mu      sync.Mutex
	jobs    map[string]*nodeHolding        // job ID → holding
	byNode  map[string]map[string]struct{} // declared node → job IDs
	byVnode map[string]map[string]struct{} // vnode name → job IDs
	// waiting holds the jobs whose committed claim is a node refusal. The
	// claim's commit hook adds and removes them; a change that can resolve a
	// conflict wakes them all, and a woken job stays until it commits again.
	waiting map[string]struct{}

	vnodes       map[string]vnodeOwnership      // vnode with jobs → its current ownership
	vnodesByNode map[string]map[string]struct{} // current node → vnodes with jobs

	// Made by the first reshare: a run without one, or without a gate, has none.
	stale       map[string]vnodeOwnership      // reshared vnode job → the ownership it still writes
	staleByNode map[string]map[string]struct{} // node a reshared job still writes → job IDs
}

func newNodeIndex() *nodeIndex {
	return &nodeIndex{
		jobs:         make(map[string]*nodeHolding),
		byNode:       make(map[string]map[string]struct{}),
		byVnode:      make(map[string]map[string]struct{}),
		waiting:      make(map[string]struct{}),
		vnodes:       make(map[string]vnodeOwnership),
		vnodesByNode: make(map[string]map[string]struct{}),
	}
}

// vnode returns the current ownership of a vnode the index tracks: one that
// jobs of the index report into.
func (ni *nodeIndex) vnode(name string) (vnodeOwnership, bool) {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	o, ok := ni.vnodes[name]
	return o, ok
}

// set records the job's holding, or drops it when h is nil. now is the
// current ownership of h's vnode; it is used only when the index does not
// track that vnode yet. set returns the jobs waiting on a conflict when the
// change can resolve one; the caller wakes them.
func (ni *nodeIndex) set(id string, h *nodeHolding, now vnodeOwnership) (wake []string) {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	old := ni.jobs[id]
	switch {
	case old == nil && h == nil:
		return nil
	case old != nil && h != nil && *old == *h:
		// An equal holding changes nothing a decision reads.
		ni.jobs[id] = h
		return nil
	}
	if h != nil && h.vnode != "" {
		if current, tracked := ni.vnodes[h.vnode]; tracked {
			now = current
		}
	}
	ni.epoch.Add(1)
	ni.dropLocked(id)
	if h != nil {
		ni.jobs[id] = h
		addIndexed(ni.byNode, h.node, id)
		if h.vnode != "" {
			if _, tracked := ni.vnodes[h.vnode]; !tracked {
				ni.vnodes[h.vnode] = now
				addIndexed(ni.vnodesByNode, now.node, h.vnode)
			}
			addIndexed(ni.byVnode, h.vnode, id)
		}
	}
	if old == nil {
		return nil
	}
	return ni.waitersLocked("")
}

// dropLocked removes the job's holding, with the old ownership it still
// writes, and the vnode it reports into when it was the vnode's last job.
func (ni *nodeIndex) dropLocked(id string) {
	old := ni.jobs[id]
	if old == nil {
		return
	}
	delete(ni.jobs, id)
	removeIndexed(ni.byNode, old.node, id)
	if old.vnode == "" {
		return
	}
	ni.unstaleLocked(id)
	removeIndexed(ni.byVnode, old.vnode, id)
	if _, used := ni.byVnode[old.vnode]; !used {
		removeIndexed(ni.vnodesByNode, ni.vnodes[old.vnode].node, old.vnode)
		delete(ni.vnodes, old.vnode)
	}
}

// rekey records that a vnode's ownership changed to now, and keeps it when
// the index tracks the vnode. An untracked vnode counts too: a job about to
// become its first holder read it from the vnode authority.
//
// A job of the vnode that now is reshared and followed the vnode until now
// keeps writing the old ownership until its rebuild: the index keeps it
// there (stale). A job that is no longer reshared follows the vnode again.
// A tracked vnode is never removed: a vnode that a job's claim was resolved
// from is named by the job's committed configuration, so the vnode route
// refuses its removal (409), file-configured vnodes are not removable, and
// an acquisition only updates its vnode.
func (ni *nodeIndex) rekey(name string, now vnodeOwnership) {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	ni.epoch.Add(1)
	old, tracked := ni.vnodes[name]
	if !tracked {
		return
	}
	removeIndexed(ni.vnodesByNode, old.node, name)
	ni.vnodes[name] = now
	addIndexed(ni.vnodesByNode, now.node, name)
	for id := range ni.byVnode[name] {
		_, wasStale := ni.stale[id]
		switch reshared := ni.jobs[id].pin.rebuilds(now); {
		case !reshared && wasStale:
			ni.unstaleLocked(id)
		case reshared && !wasStale:
			if ni.stale == nil {
				ni.stale = make(map[string]vnodeOwnership)
				ni.staleByNode = make(map[string]map[string]struct{})
			}
			ni.stale[id] = old
			addIndexed(ni.staleByNode, old.node, id)
		}
	}
}

func (ni *nodeIndex) unstaleLocked(id string) {
	o, ok := ni.stale[id]
	if !ok {
		return
	}
	delete(ni.stale, id)
	removeIndexed(ni.staleByNode, o.node, id)
}

// refuse drops the holding of a job whose claim is now a node refusal, and
// records it as waiting. It returns the other waiting jobs when a holding was
// dropped; the caller wakes them.
func (ni *nodeIndex) refuse(id string) (wake []string) {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	ni.waiting[id] = struct{}{}
	if ni.jobs[id] == nil {
		return nil
	}
	ni.epoch.Add(1)
	ni.dropLocked(id)
	return ni.waitersLocked(id)
}

// unwait forgets a job whose claim is no longer a node refusal.
func (ni *nodeIndex) unwait(id string) {
	ni.mu.Lock()
	delete(ni.waiting, id)
	ni.mu.Unlock()
}

// waiters returns the jobs waiting on a conflict.
func (ni *nodeIndex) waiters() []string {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	return ni.waitersLocked("")
}

func (ni *nodeIndex) waitersLocked(except string) []string {
	var ids []string
	for id := range ni.waiting {
		if id != except {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// isWaiting reports whether the job waits on a conflict.
func (ni *nodeIndex) isWaiting(id string) bool {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	_, ok := ni.waiting[id]
	return ok
}

// holding returns the job's holding.
func (ni *nodeIndex) holding(id string) (nodeHolding, bool) {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	h := ni.jobs[id]
	if h == nil {
		return nodeHolding{}, false
	}
	return *h, true
}

// conflict returns the smallest label of another job that writes node with
// a different sharing than sharing, or "" when there is none. Jobs of the
// vnode named skip are not compared, also those that still write an old
// ownership of it: they share it by definition. The cost is the number of
// jobs that write node.
func (ni *nodeIndex) conflict(id, node string, sharing nodeSharing, skip string) string {
	if node == "" {
		return ""
	}
	ni.mu.Lock()
	defer ni.mu.Unlock()
	var found string
	consider := func(other string) {
		if other == id {
			return
		}
		if label := ni.jobs[other].label; found == "" || label < found {
			found = label
		}
	}
	for other := range ni.byNode[node] {
		if ni.jobs[other].sharing != sharing {
			consider(other)
		}
	}
	for name := range ni.vnodesByNode[node] {
		if name == skip || ni.vnodes[name].nodeSharing == sharing {
			continue
		}
		for other := range ni.byVnode[name] {
			consider(other)
		}
	}
	for other := range ni.staleByNode[node] {
		if ni.jobs[other].vnode != skip && ni.stale[other].nodeSharing != sharing {
			consider(other)
		}
	}
	return found
}

// mismatch describes how the old ownerships the index keeps disagree with
// its holdings and vnodes, or returns "" when every job reshared against its
// vnode is kept at one old ownership and no other job is.
func (ni *nodeIndex) mismatch() string {
	ni.mu.Lock()
	defer ni.mu.Unlock()
	for id, h := range ni.jobs {
		if h.vnode == "" {
			continue
		}
		now, tracked := ni.vnodes[h.vnode]
		_, stale := ni.stale[id]
		if tracked && h.pin.rebuilds(now) != stale {
			return fmt.Sprintf("job %s: reshared against vnode %s is %v, kept at an old ownership is %v",
				id, h.vnode, h.pin.rebuilds(now), stale)
		}
	}
	for id, o := range ni.stale {
		if h := ni.jobs[id]; h == nil || h.vnode == "" {
			return fmt.Sprintf("job %s is kept at an old vnode ownership without a vnode holding", id)
		}
		if _, ok := ni.staleByNode[o.node][id]; o.node != "" && !ok {
			return fmt.Sprintf("job %s is kept at node %s, which does not list it", id, o.node)
		}
	}
	for node, ids := range ni.staleByNode {
		for id := range ids {
			if o, ok := ni.stale[id]; !ok || o.node != node {
				return fmt.Sprintf("node %s lists job %s, which is not kept there", node, id)
			}
		}
	}
	return ""
}

func addIndexed(index map[string]map[string]struct{}, key, id string) {
	if key == "" {
		return
	}
	ids := index[key]
	if ids == nil {
		ids = make(map[string]struct{})
		index[key] = ids
	}
	ids[id] = struct{}{}
}

func removeIndexed(index map[string]map[string]struct{}, key, id string) {
	if ids := index[key]; ids != nil {
		delete(ids, id)
		if len(ids) == 0 {
			delete(index, key)
		}
	}
}

// nodeConflictError is the public reason a job breaks the node rule.
func nodeConflictError(other string) error {
	message := fmt.Sprintf(
		"high availability: the job writes the same node as job '%s', which is shared differently; "+
			"jobs of one node need the same ha setting",
		other,
	)
	return dyncfg.NewPublicError(message, fmt.Errorf("%s", message))
}

// sameSource reports whether two holdings name the same node source: the
// same vnode, or the same declared node and sharing.
func (h *nodeHolding) sameSource(other nodeHolding) bool {
	return h.vnode == other.vnode && h.node == other.node && h.sharing == other.sharing
}
