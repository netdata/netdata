// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
)

// Unit is the ownership unit of a shared job.
type Unit struct {
	// ID is the unit identifier, valid under ownership.ValidUnitID.
	ID string
	// Group is the job's group; empty means the provider's only group.
	Group string
	// Node is the canonical GUID of the node the job writes when its
	// configuration names it: the GUID of the configured vnode it reports
	// into, or the node GUID its collector declares. Empty when unknown.
	Node string
	// Label names the job for operators by its plugin, module and job names;
	// it holds no address, credential or other target value.
	Label Label
}

// Label is the readable, secret-free description of the job holding a unit.
type Label struct {
	Plugin string
	Module string
	Job    string
}

// Job is what the resolver needs to know about a job.
type Job struct {
	Plugin string // plugin name, for example "go.d"
	Module string
	Name   string
	// Option is the job's own option, or the module default it inherited;
	// nil when not set.
	Option *Option
	// Vnode is the configured vnode the job references; nil when none.
	Vnode *Vnode
}

// Vnode is a configured vnode as the resolver sees it.
type Vnode struct {
	Name   string
	GUID   string
	Option *Option
}

// Declare returns the collector's target identity. The resolver calls it
// only for a shared job that does not report into a vnode.
type Declare func() (TargetIdentity, error)

// Shared reports whether the job is shared, without resolving its unit.
// A job that references a configured vnode is shared exactly when the vnode
// is.
func (j Job) Shared() bool {
	if j.Vnode != nil {
		return j.Vnode.Option.Shared()
	}
	return j.Option.Shared()
}

// Check validates the job-level rules that need no collector: a job that
// references a configured vnode carries no option of its own, and the
// options are valid.
func (j Job) Check() error {
	if j.Vnode != nil && j.Option != nil {
		return errors.New("the job reports into a vnode; set " + OptionKey + " on the vnode definition instead")
	}
	if err := j.Option.Validate(); err != nil {
		return err
	}
	if j.Vnode != nil {
		return j.Vnode.Option.Validate()
	}
	return nil
}

// Node returns the canonical GUID of the vnode, or "" when it is not a UUID.
func (v Vnode) Node() string {
	node, _ := canonicalGUID(v.GUID)
	return node
}

// Unit returns the unit every job that reports into the vnode shares, with
// no label. ok is false when the vnode is not shared.
func (v Vnode) Unit() (unit Unit, ok bool, err error) {
	if err := v.Option.Validate(); err != nil {
		return Unit{}, false, err
	}
	if !v.Option.Shared() {
		return Unit{}, false, nil
	}
	unit.Group = v.Option.Group
	if v.Option.Name != "" {
		unit.ID = manualID(v.Option.Name)
		unit.Node = v.Node() // the unit does not depend on it
	} else {
		if unit.Node, err = canonicalGUID(v.GUID); err != nil {
			return Unit{}, false, fmt.Errorf("vnode: %w", err)
		}
		unit.ID = TypeNode + ":" + unit.Node
	}
	if !ownership.ValidUnitID(unit.ID) {
		return Unit{}, false, errors.New("ownership unit: identifier exceeds the unit limits")
	}
	return unit, true, nil
}

// Resolve returns the ownership unit of a shared job, in the order manual
// name, node, target identity, job name. ok is false when the job is not
// shared. declare may be nil for a collector that declares nothing.
//
// declare is called only for a shared job that does not report into a
// vnode. For a job with a manual name it only names the node: an error
// then leaves the node unknown and does not fail the job, unless it is a
// ConfigRejection.
func Resolve(j Job, declare Declare) (unit Unit, ok bool, err error) {
	if err := j.Check(); err != nil {
		return Unit{}, false, err
	}
	if !j.Shared() {
		return Unit{}, false, nil
	}
	if j.Plugin == "" || j.Module == "" || j.Name == "" ||
		strings.Contains(j.Plugin, ":") || strings.Contains(j.Module, ":") {
		return Unit{}, false, errors.New("ownership unit: invalid job identity")
	}
	label := Label{
		Plugin: j.Plugin,
		Module: j.Module,
		Job:    j.Name,
	}

	if j.Vnode != nil {
		if unit, _, err = j.Vnode.Unit(); err != nil {
			return Unit{}, false, err
		}
		unit.Label = label
		return unit, true, nil
	}

	opt := j.Option
	unit = Unit{
		Group: opt.Group,
		Label: label,
	}
	if opt.Name != "" {
		unit.ID = manualID(opt.Name)
		if declare != nil {
			ti, err := declare()
			if _, rejected := errors.AsType[*ConfigRejection](err); rejected {
				return Unit{}, false, err
			}
			if err == nil {
				unit.Node, _ = canonicalGUID(ti.NodeGUID)
			}
		}
	} else {
		var ti TargetIdentity
		if declare != nil {
			if ti, err = declare(); err != nil {
				return Unit{}, false, err
			}
		}
		switch {
		case ti.NodeGUID != "":
			if unit.Node, err = canonicalGUID(ti.NodeGUID); err == nil {
				unit.ID = TypeNode + ":" + unit.Node
			}
		case len(ti.Input) > 0:
			unit.ID, err = targetID(j.Plugin, j.Module, ti.Input)
		default:
			unit.ID, err = jobID(j.Plugin, j.Module, j.Name)
		}
		if err != nil {
			return Unit{}, false, err
		}
	}
	if !ownership.ValidUnitID(unit.ID) {
		return Unit{}, false, errors.New("ownership unit: identifier exceeds the unit limits")
	}
	return unit, true, nil
}
