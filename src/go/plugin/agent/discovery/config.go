// SPDX-License-Identifier: GPL-3.0-or-later

package discovery

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

type (
	PluginIdentity struct {
		Name string
	}
	PathsConfig struct {
		CollectorsConfigWatchPath []string
		ServiceDiscoveryConfigDir multipath.MultiPath
	}
	BuildContext struct {
		Epoch        uint64
		Attempts     jobmgr.ProcessAttemptAuthority
		RunMode      policy.RunModePolicy
		Identity     PluginIdentity
		DyncfgOutput dyncfg.Output
		Paths        PathsConfig
		Registry     confgroup.Registry
		ReadPaths    []string
		DummyNames   []string
		FnReg        dyncfg.PreparedRegistry
		// Ownership is the run's collection ownership; nil when the plugin
		// has no ownership gate.
		Ownership PipelineOwnership
	}

	// PipelineOwnership is the plugin's collection ownership as a service
	// discovery pipeline sees it: a shared pipeline holds its unit under its
	// own key and runs only while the unit is collected here. The ownership
	// gate's per-run binding implements it.
	PipelineOwnership interface {
		Hold(key string, unit ownershipunit.Unit, wake func())
		Release(key string)
		Granted(key string) (collect, registered bool)
		Installed(key string)
		Stopped(key string)
	}
)

type PipelineConfig struct {
	BuildContext BuildContext
	Providers    *ProviderCatalog
}

func validatePipelineConfig(cfg PipelineConfig) error {
	if len(cfg.BuildContext.Registry) == 0 {
		return errors.New("empty config registry")
	}
	if cfg.Providers == nil || cfg.Providers.Len() == 0 {
		return errors.New("provider catalog not set")
	}
	return nil
}
