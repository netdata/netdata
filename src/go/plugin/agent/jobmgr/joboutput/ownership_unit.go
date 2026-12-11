// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// checkOwnershipOption validates the job's high availability option without a
// vnode lookup or a collector: its grammar, and that a job reporting into a
// configured vnode carries none of its own.
func checkOwnershipOption(config confgroup.Config) error {
	if config.HA() == nil {
		return nil
	}
	opt, err := ownershipunit.ParseOption(config.HA())
	if err != nil {
		return ownershipOptionError(err)
	}
	job := ownershipunit.Job{Option: opt}
	if config.Vnode() != "" {
		job.Vnode = &ownershipunit.Vnode{Name: config.Vnode()}
	}
	return ownershipOptionError(job.Check())
}

// resolveOwnershipUnit returns the ownership unit of a shared job, or nil for
// a job that is not shared. Jobs that set no option and reference no shared
// vnode return before any allocation or collector call.
func (f *Factory) resolveOwnershipUnit(
	ctx context.Context,
	config confgroup.Config,
	vnode jobruntime.VnodeSnapshot,
) (*ownershipunit.Unit, error) {
	if config.HA() == nil && vnode.HA == nil {
		return nil, nil
	}
	opt, err := ownershipunit.ParseOption(config.HA())
	if err != nil {
		return nil, ownershipOptionError(err)
	}
	job := ownershipunit.Job{
		Plugin: f.config.PluginName,
		Module: config.Module(),
		Name:   config.Name(),
		Option: opt,
	}
	if config.Vnode() != "" {
		job.Vnode = &ownershipunit.Vnode{Name: config.Vnode(), Option: vnode.HA}
		if vnode.Vnode != nil {
			job.Vnode.GUID = vnode.Vnode.GUID
		}
	}
	unit, shared, err := ownershipunit.Resolve(job, func() (ownershipunit.TargetIdentity, error) {
		return f.config.ConfigModules.TargetIdentity(ctx, config)
	})
	if err != nil || !shared {
		return nil, ownershipOptionError(err)
	}
	return &unit, nil
}

// ownershipOptionError classifies a resolution failure as invalid
// configuration. Its message quotes no configured value, so it stays public
// when the job's configuration holds secret references.
func ownershipOptionError(err error) error {
	if err == nil {
		return nil
	}
	return withJobConfigFailure(
		invalidJobConfiguration(dyncfg.NewPublicError("high availability: "+err.Error(), err)),
		"configuration",
		"invalid_configuration",
	)
}

// TargetIdentity returns the collector's target identity for a job. The
// collector declares it on a fresh module that holds only its defaults,
// decoding just its identifying fields from the configuration as written:
// secret references are not resolved, and no other field is decoded. A
// collector without the capability declares nothing. Every error quotes no
// configured value.
func (cmf *ConfigModuleFactory) TargetIdentity(
	ctx context.Context,
	config confgroup.Config,
) (identity ownershipunit.TargetIdentity, err error) {
	if ctx == nil || config == nil {
		return ownershipunit.TargetIdentity{}, errors.New("job output: invalid target identity request")
	}
	probe, err := cmf.construct(config.Module())
	if err != nil {
		return ownershipunit.TargetIdentity{}, errors.New("the collector cannot be created")
	}
	defer func() {
		if cleanupErr := probe.cleanup(context.WithoutCancel(ctx)); cleanupErr != nil && err == nil {
			identity, err = ownershipunit.TargetIdentity{}, errors.New("the collector failed to clean up")
		}
	}()
	identifier, ok := probe.module.(collectorapi.TargetIdentifier)
	if !ok {
		return ownershipunit.TargetIdentity{}, nil
	}
	return callTargetIdentity(identifier, ownershipunit.ConfigDecoder(config))
}

func callTargetIdentity(
	identifier collectorapi.TargetIdentifier,
	decode func(into any) error,
) (identity ownershipunit.TargetIdentity, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			identity, err = ownershipunit.TargetIdentity{}, errors.New("the collector panicked declaring its target")
		}
	}()
	if identity, err = identifier.TargetIdentity(decode); err != nil {
		if errors.Is(err, ownershipunit.ErrConfigDecode) {
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrConfigDecode
		}
		// A rejection's message is public by contract; keep it a rejection
		// so that Resolve fails a job with a manual name too.
		if rejection, ok := errors.AsType[*ownershipunit.ConfigRejection](err); ok {
			return ownershipunit.TargetIdentity{}, rejection
		}
		// Collector messages may quote configured values; keep only a public one.
		if public, ok := dyncfg.PublicMessage(err); ok {
			return ownershipunit.TargetIdentity{}, errors.New(public)
		}
		return ownershipunit.TargetIdentity{}, errors.New("the collector cannot identify its target from the configuration")
	}
	return identity, nil
}
