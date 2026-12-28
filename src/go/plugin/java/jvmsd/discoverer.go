// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

const (
	discovererType = "jvm"
	provider       = "sd:" + discovererType
)

//go:embed "config_schema_jvm.json"
var configSchema string

// config is empty, because no part of the discovery is a decision of the user.
type config struct{}

// Registry contains the only discoverer of java.plugin. The probe returns why the
// JVMs of this host cannot be listed, if so.
func Registry(apps *Applications, probe func(context.Context) error) sd.Registry {
	return sd.NewRegistry(sd.NewDescriptor(
		discovererType,
		configSchema,
		func(raw json.RawMessage) (cfg config, err error) { return cfg, json.Unmarshal(raw, &cfg) },
		func(_ config, info model.PipelineInfo) ([]model.Discoverer, error) {
			return []model.Discoverer{newDiscoverer(apps, probe, info.Name)}, nil
		},
	))
}

// discoverer brings the known applications to one pipeline.
type discoverer struct {
	apps   *Applications
	probe  func(context.Context) error
	source string
}

func newDiscoverer(apps *Applications, probe func(context.Context) error, pipeline string) *discoverer {
	return &discoverer{
		apps:  apps,
		probe: probe,
		// An edited rule replaces the jobs of the old one at once only when both have
		// the same source. Of all pipelines with one name, only one runs at a time.
		source: fmt.Sprintf("discoverer=%s,host=localhost,pipeline=%s", discovererType, pipeline),
	}
}

func (d *discoverer) String() string { return provider }

// Discover sends all targets at once and after every change, until ctx ends.
func (d *discoverer) Discover(ctx context.Context, out chan<- []model.TargetGroup) {
	changes, leave := d.apps.follow()
	defer leave()
	for {
		// An empty group removes all jobs, so nothing is sent before the first list.
		if targets, ok := d.apps.targets(); ok {
			model.SendTargetGroup(ctx, out, &targetGroup{
				source:  d.source,
				targets: targets,
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-changes:
		}
	}
}

// publicErrors have a fixed text. Other errors can contain paths of the host.
var publicErrors = []error{host.ErrStopped, jvm.ErrHidden, jvm.ErrTooMany}

// Test reports why no application can be found.
func (d *discoverer) Test(ctx context.Context) error {
	err := d.probe(ctx)
	if err == nil {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	for _, public := range publicErrors {
		if errors.Is(err, public) {
			return dyncfg.NewPublicError(public.Error(), err)
		}
	}
	return err
}
