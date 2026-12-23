// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
)

const (
	maxAttempts  = 256
	maxProducers = 6
)

type targetState struct {
	protocol.Process
	Status, Detail string
	Residual       bool
}

type admission struct {
	instance, application string
	uid                   uint32
}

// A missing row can mean a partial scan. Retire only on confirmed exit or reuse.
func processGone(root string, p protocol.Process) bool {
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(p.PID), "stat"))
	if err != nil {
		if !os.IsNotExist(err) {
			return false
		}
		// With hidepid, a live process can be invisible to the plugin account.
		// Signal 0 checks existence without delivering a signal. Permission denial
		// is consistent with a running application owned by another user.
		process, err := os.FindProcess(p.PID)
		if err != nil {
			return false
		}
		defer process.Release()
		err = process.Signal(syscall.Signal(0))
		return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
	}
	end := strings.LastIndex(string(data), ") ")
	if end < 0 {
		return false
	}
	fields := strings.Fields(string(data)[end+2:])
	if len(fields) <= 19 {
		return false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	return err == nil && (start != p.StartTime || fields[0] == "Z" || fields[0] == "X" || fields[0] == "x")
}

func (c *Collector) admit(a attempt) {
	c.register(a, c.ingress.Restore)
}

func (c *Collector) register(a attempt, admit func(instance, application string)) {
	if a.Status == protocol.Blocked || a.Process.PriorLoad {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.credentials[sha256.Sum256([]byte(a.Token))] = admission{
		instance: a.Process.Instance(), application: a.Process.Application, uid: a.Process.UID,
	}
	admit(a.Process.Instance(), a.Process.Application)
}

func (c *Collector) revoke(instance string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revokeLocked(instance)
}

func (c *Collector) revokeLocked(instance string) {
	for token, a := range c.credentials {
		if a.instance == instance {
			delete(c.credentials, token)
		}
	}
	c.ingress.Remove(instance)
	delete(c.metrics.observed, instance)
}

func (c *Collector) setTarget(t targetState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.targets[t.Instance()] = t
}

func sameTarget(a, b protocol.Process) bool {
	return a.Instance() == b.Instance() && a.UID == b.UID && a.GID == b.GID && a.Application == b.Application
}

func (c *Collector) markDiscoveryUnavailable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, target := range c.targets {
		target.Status, target.Detail = "Unverified", "Java discovery unavailable"
		c.targets[key] = target
	}
}

// A boot marker can be the only evidence left after the journal is lost.
// Return the identity to display and whether the journal needs to be saved.
func (j *journal) recoverPriorLoad(p protocol.Process) (protocol.Process, bool) {
	key := p.Instance()
	a, exists := j.state.Attempts[key]
	if p.Application == "" {
		// A partial scan must not revoke a validated producer.
		if exists {
			p = a.Process
			p.PriorLoad = true
		} else {
			p.Application = "java"
		}
	}
	// A refusal applies only to this journal. Another installation may
	// subsequently have loaded the same JVM. A marker proves possible
	// cost but never grants admission.
	if !exists || a.Status == protocol.Blocked {
		// Store only the information needed to identify a residual JVM.
		prior := protocol.Process{
			BootID: p.BootID, PID: p.PID, StartTime: p.StartTime,
			UID: p.UID, Application: p.Application, PriorLoad: true,
		}
		j.state.Attempts[key] = attempt{Process: prior, Status: protocol.Unknown}
		return p, true
	}
	return p, false
}

func (c *Collector) reconcile(j *journal, found []protocol.Process, policy consent.Policy, active string) ([]protocol.Process, error) {
	live := make(map[string]bool, len(found))
	// The helper may see a replacement JVM even when the plugin cannot read
	// /proc/PID/stat. A marker alone is not a current process observation.
	observedStart := make(map[int]uint64, len(found))
	for _, p := range found {
		if p.BootID != j.state.BootID || p.PID <= 0 || p.StartTime == 0 || live[p.Instance()] {
			return nil, errors.New("inconsistent Java discovery")
		}
		live[p.Instance()] = true
		if p.Application != "" {
			observedStart[p.PID] = max(observedStart[p.PID], p.StartTime)
		}
	}
	changed := false
	var pending []protocol.Process
	for _, p := range found {
		key := p.Instance()
		if observedStart[p.PID] > p.StartTime {
			delete(live, key)
			continue
		}
		markerOnly := p.PriorLoad && p.Application == ""
		if p.PriorLoad {
			var recovered bool
			p, recovered = j.recoverPriorLoad(p)
			changed = changed || recovered
		}
		a, exists := j.state.Attempts[key]
		t := targetState{Process: p, Residual: exists && a.Status != protocol.Blocked}
		switch {
		case !policy.Allows(p.UID):
			t.Status, t.Detail = "Excluded", "Service account excluded by local policy"
			c.revoke(key)
		case markerOnly:
			t.Status, t.Detail = "Unverified", "Process missing from discovery"
		case !p.Eligible || p.UID == 0 || p.GID == 0:
			t.Status, t.Detail = "Unsupported", p.Reason
			c.revoke(key)
		case exists && a.Process.PriorLoad:
			t.Status, t.Detail = a.Status, "Previous load possible. Restart the application to recover monitoring."
		case exists && !sameTarget(p, a.Process):
			t.Status, t.Detail = "Changed", "Process credentials or application changed"
			c.revoke(key)
		case exists:
			t.Status, t.Detail = a.Status, a.Detail
			if active == key {
				t.Status = "Attaching"
			}
			c.admit(a)
		default:
			t.Status = "Queued"
			pending = append(pending, p)
		}
		c.setTarget(t)
	}
	if c.retireMissing(j, live, observedStart, policy, active) {
		changed = true
	}
	c.mu.Lock()
	for key := range c.targets {
		if !live[key] {
			delete(c.targets, key)
		}
	}
	c.mu.Unlock()
	if changed {
		return pending, j.save()
	}
	return pending, nil
}

// A missing JVM may still be running. Preserve its admission until exit or
// PID reuse is confirmed, and never retire an in-flight attempt.
func (c *Collector) retireMissing(j *journal, live map[string]bool, observedStart map[int]uint64, policy consent.Policy, active string) bool {
	changed := false
	for key, a := range j.state.Attempts {
		if live[key] {
			continue
		}
		replaced := observedStart[a.Process.PID] > a.Process.StartTime
		if active != key && (replaced || processGone(c.runtime.ProcDir, a.Process)) {
			c.revoke(key)
			delete(j.state.Attempts, key)
			changed = true
			continue
		}
		t := targetState{
			Process: a.Process, Status: "Unverified", Detail: "Process missing from discovery",
			Residual: a.Status != protocol.Blocked,
		}
		if !policy.Allows(a.Process.UID) {
			c.revoke(key)
		}
		c.setTarget(t)
		live[key] = true
	}
	return changed
}
