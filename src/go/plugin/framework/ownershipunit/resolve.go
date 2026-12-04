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
// only when the unit depends on it.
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

// Resolve returns the ownership unit of a shared job, in the order manual
// name, node, target identity, job name. ok is false when the job is not
// shared. declare may be nil for a collector that declares nothing.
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

	opt := j.Option
	if j.Vnode != nil {
		opt = j.Vnode.Option
	}
	unit = Unit{
		Group: opt.Group,
		Label: Label{Plugin: j.Plugin, Module: j.Module, Job: j.Name},
	}

	switch {
	case opt.Name != "":
		unit.ID = manualID(opt.Name)
	case j.Vnode != nil:
		if unit.ID, err = nodeID(j.Vnode.GUID); err != nil {
			return Unit{}, false, fmt.Errorf("vnode: %w", err)
		}
	default:
		var ti TargetIdentity
		if declare != nil {
			if ti, err = declare(); err != nil {
				return Unit{}, false, err
			}
		}
		switch {
		case ti.NodeGUID != "":
			unit.ID, err = nodeID(ti.NodeGUID)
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
