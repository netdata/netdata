// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"fmt"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// Private to participating collector registrations. The Agent appends the
// envelope after validating the public command, or sends a restore directly.
const commandRestore dyncfg.Command = "restore"

type restoreCommandKey struct{}

type restoreCommand struct {
	generation string
	revision   uint64
	child      bool
	policy     string
	selection  string
}

type restoreDisposition uint8

const (
	restorePending restoreDisposition = iota
	restoreAdopted
	restoreBlocked
)

// The publication can disappear while authorized retries continue. Keep
// disposition and revision on the candidate independently of listed health.
type candidateRestore struct {
	generation  string
	revision    uint64
	disposition restoreDisposition
	policy      string
	selection   string
}

func (r candidateRestore) blocked() bool { return r.disposition == restoreBlocked }

func (r *candidateRecord) unlisted() bool {
	return r != nil && r.Restore.generation != "" && r.Binding != nil && !r.Binding.Listed
}

func (v *candidateView) hiddenStock() bool {
	return v != nil && v.Restore.disposition == restoreAdopted && v.Restore.generation != "" &&
		v.Binding != nil && !v.Binding.Listed && v.Binding.Config.SourceType() == confgroup.TypeStock
}

func restoreTemplates(config DynCfgJobControllerConfig) map[string]string {
	if !config.Restore {
		return nil
	}
	templates := make(map[string]string)
	for name, creator := range config.Modules {
		if creator.InstancePolicy == collectorapi.InstancePolicyPerJob {
			templates[name] = fmt.Sprintf("g%dt%d", config.Generation, len(templates)+1)
		}
	}
	return templates
}

func restoreRegistration(generation, role string) netdataapi.ConfigRestore {
	if generation == "" {
		return netdataapi.ConfigRestore{}
	}
	return netdataapi.ConfigRestore{Generation: generation, Role: role}
}

func (dcjc *DynCfgJobController) bindingGeneration(binding *candidateBinding) string {
	if dcjc.templates == nil {
		return ""
	}
	return fmt.Sprintf("g%db%d", dcjc.generation, binding.Stamp)
}

func (dcjc *DynCfgJobController) parseRestoreCommand(
	request *DynCfgJobRequest,
	command dyncfg.Command,
) (restoreCommand, dynCfgFailure) {
	var wire restoreCommand
	if dcjc.templates == nil {
		if command == commandRestore {
			return wire, newDynCfgFailure(failureNotImplemented, "collector restore was not negotiated.")
		}
		return wire, dynCfgFailure{}
	}
	invalid := newDynCfgFailure(failureBadRequest, "invalid collector registration envelope.")
	args := request.Args
	var revision string
	if command == commandRestore {
		if len(args) != 6 && len(args) != 7 {
			return wire, invalid
		}
		wire.generation, revision = args[2], args[3]
		wire.policy, wire.selection = args[4], args[5]
		wire.child = len(args) == 7
		switch wire.selection {
		case "file", "current":
			if wire.child {
				return wire, invalid
			}
		case "blocked", "saved":
		default:
			return wire, invalid
		}
		if wire.policy != "enabled" && wire.policy != "disabled" &&
			!(wire.policy == "unknown" && wire.selection == "blocked") {
			return wire, invalid
		}
		if wire.selection != "saved" && request.HasPayload {
			return wire, invalid
		}
	} else {
		n := len(args)
		if n < 5 || args[n-3] != "restore-v1" {
			switch command {
			case dyncfg.CommandGet, dyncfg.CommandSchema, dyncfg.CommandTest, dyncfg.CommandUserconfig:
				return wire, dynCfgFailure{}
			default:
				return wire, invalid
			}
		}
		wire.generation, revision = args[n-2], args[n-1]
		request.Args = args[:n-3]
		switch command {
		case dyncfg.CommandAdd, dyncfg.CommandTest, dyncfg.CommandUserconfig:
		default:
			if len(request.Args) != 2 {
				return wire, invalid
			}
		}
	}
	var err error
	wire.revision, err = strconv.ParseUint(revision, 10, 64)
	if err != nil || wire.revision == 0 || !netdataapi.ValidRestoreGeneration(wire.generation) {
		return wire, invalid
	}
	return wire, dynCfgFailure{}
}

var unavailableRestore = jobFailure{
	class:   failureUnavailable,
	message: "saved configuration is unavailable; repair the configuration before activation.",
}

func (dcjc *DynCfgJobController) checkRegistration(target dynCfgTarget) dynCfgFailure {
	state := dcjc.candidates.view(target.resourceID)
	var r candidateRestore
	if state != nil {
		r = state.Restore
	}
	wire := target.wire
	stale := newDynCfgFailure(failureUnavailable, "collector registration has changed; retry the command.")
	if target.command == dyncfg.CommandGet && wire.generation == "" {
		return dynCfgFailure{}
	}
	if wire.child || target.command == dyncfg.CommandAdd {
		if dcjc.templates[target.module] != wire.generation {
			return stale
		}
	} else if r.generation == "" || wire.generation != r.generation {
		return stale
	}
	if target.command == dyncfg.CommandGet {
		return dynCfgFailure{}
	}
	if state != nil && state.Binding != nil && !state.Binding.Listed && wire.selection != "current" && target.command != dyncfg.CommandAdd {
		return stale
	}
	if wire.revision < r.revision {
		return stale
	}
	if target.command == commandRestore {
		if wire.revision == r.revision {
			if r.disposition == restorePending || r.policy != wire.policy || r.selection != wire.selection {
				return stale
			}
			return dynCfgFailure{}
		}
		if r.disposition != restorePending {
			// A policy change can overtake the original adoption reply.
			// An intervening public edit clears the decision selection.
			if r.selection != wire.selection || r.policy == "unknown" && wire.policy != "unknown" {
				return stale
			}
			return dynCfgFailure{}
		}
		if (r.selection == "current") != (wire.selection == "current") && wire.selection != "blocked" {
			return stale
		}
		return dynCfgFailure{}
	}
	if wire.revision == r.revision {
		return stale
	}
	if target.command == dyncfg.CommandAdd {
		// The Agent can reserve a new job over unsaved, unlisted stock.
		if r.pendingFile() || state.hiddenStock() {
			return dynCfgFailure{}
		}
		if r.generation != "" || state != nil && state.Binding != nil {
			return newDynCfgFailure(failureBadRequest, "collector job already exists.")
		}
		return dynCfgFailure{}
	}
	if r.disposition == restorePending {
		return newDynCfgFailure(failureUnavailable, "waiting for the Agent to restore this job; retry the command.")
	}
	if r.blocked() {
		if r.policy != "unknown" {
			switch target.command {
			case dyncfg.CommandUpdate, dyncfg.CommandDisable, dyncfg.CommandRemove:
				return dynCfgFailure{}
			}
		}
		return dynCfgFailure{valid: true, failure: unavailableRestore}
	}
	return dynCfgFailure{}
}

func (r candidateRestore) pendingFile() bool {
	return r.generation != "" && r.disposition == restorePending && r.selection == ""
}
