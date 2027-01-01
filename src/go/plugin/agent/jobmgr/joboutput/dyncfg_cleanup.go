// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"bytes"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func (dcjc *DynCfgJobController) configCreateCleanup(
	config dyncfg.GraphConfig,
	sourceType string,
	source string,
	configType dyncfg.ConfigType,
) lifecycle.TaskCleanup {
	registration := restoreRegistration(dcjc.registrationGeneration(config.ID), "publish")
	return dcjc.registrationCleanup(config, sourceType, source, configType, registration, false)
}

func (dcjc *DynCfgJobController) registrationGeneration(id string) string {
	if dcjc.templates != nil {
		if state := dcjc.candidates.view(id); state != nil {
			return state.Restore.generation
		}
	}
	return ""
}

func (dcjc *DynCfgJobController) registrationCleanup(
	config dyncfg.GraphConfig,
	sourceType string,
	source string,
	configType dyncfg.ConfigType,
	registration netdataapi.ConfigRestore,
	blocked bool,
) lifecycle.TaskCleanup {
	id := dcjc.configID(config.Module, config.Name)
	commands := dyncfg.JoinCommands(
		dyncfg.CommandSchema,
		dyncfg.CommandGet,
		dyncfg.CommandEnable,
		dyncfg.CommandDisable,
		dyncfg.CommandUpdate,
		dyncfg.CommandRestart,
		dyncfg.CommandTest,
		dyncfg.CommandUserconfig,
	)
	if (blocked || sourceType == confgroup.TypeDyncfg) && configType == dyncfg.ConfigTypeJob {
		commands += " " + string(dyncfg.CommandRemove)
	}
	// Do not inherit a predecessor's ownership wait when a different
	// identity takes the same output lane or requests fresh policy.
	status := dyncfg.Status(config.Status)
	if registration.Role != "request" && registration.Role != "added" && dcjc.ownershipGate() != nil {
		if state := dcjc.candidates.view(config.ID); state != nil && state.Identity == (jobIdentity{Module: config.Module, Name: config.Name}) {
			status = dcjc.publishedStatus(config.ID, status)
		}
	}
	return dcjc.protocolCleanup(func(api *netdataapi.API) error {
		return api.TryCONFIGCREATE(
			netdataapi.ConfigOpts{
				ID:                id,
				Status:            status.String(),
				ConfigType:        configType.String(),
				Path:              dcjc.path,
				SourceType:        sourceType,
				Source:            source,
				SupportedCommands: commands,
				Restore:           registration,
			},
		)
	})
}

func (dcjc *DynCfgJobController) configStatusCleanup(id string, status dyncfg.Status) lifecycle.TaskCleanup {
	return dcjc.protocolCleanup(func(api *netdataapi.API) error {
		return api.TryCONFIGSTATUSGeneration(dcjc.externalID(id), dcjc.publishedStatus(id, status).String(), dcjc.registrationGeneration(id))
	})
}

// configRestatementCleanup resends the status of a record the command left
// unchanged, or whose ownership wait it kept.
func (dcjc *DynCfgJobController) configRestatementCleanup(id string, status dyncfg.Status) lifecycle.TaskCleanup {
	return dcjc.protocolCleanup(func(api *netdataapi.API) error {
		return api.TryCONFIGSTATUSGeneration(dcjc.externalID(id), dcjc.restatedStatus(id, status).String(), dcjc.registrationGeneration(id))
	})
}

// A hidden stock job still has retry authority. Keep its template policy
// addressable until a relist publishes a new generation or inventory withdraws it.
func (dcjc *DynCfgJobController) unlistCleanup(delta *candidateDelta) lifecycle.TaskCleanup {
	id := delta.after.Identity
	externalID := dcjc.configID(id.Module, id.Name)
	r := &delta.after.Restore
	if dcjc.templates[id.Module] == "" {
		r.generation = ""
		return dcjc.configDeleteCleanup(externalID, delta.name)
	}
	if delta.before.unlisted() {
		return func() error { return nil }
	}
	r.policy, r.selection = "enabled", "current"
	return dcjc.protocolCleanup(func(api *netdataapi.API) error {
		return api.TryCONFIGUNLIST(externalID, r.generation)
	})
}

func (dcjc *DynCfgJobController) configDeleteCleanup(externalID, id string) lifecycle.TaskCleanup {
	generation := dcjc.registrationGeneration(id)
	if dcjc.templates != nil && generation == "" {
		// A failed stock retry may already be unlisted.
		return func() error { return nil }
	}
	return dcjc.protocolCleanup(func(api *netdataapi.API) error {
		return api.TryCONFIGDELETEGeneration(externalID, generation)
	})
}

func (dcjc *DynCfgJobController) protocolCleanup(build func(*netdataapi.API) error) lifecycle.TaskCleanup {
	if dcjc == nil || build == nil {
		return func() error {
			return errors.New("job output: invalid DynCfg protocol cleanup")
		}
	}
	var payload bytes.Buffer
	if err := build(netdataapi.New(&payload)); err != nil {
		return func() error { return err }
	}
	prepared, err := lifecycle.PrepareProtocolFrame(payload.Bytes())
	if err != nil {
		return func() error { return err }
	}
	return func() error {
		return dcjc.frames.CommitPreparedProtocolFrame(prepared)
	}
}
