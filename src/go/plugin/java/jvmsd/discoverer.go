// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"bytes"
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

// lister returns the JVMs of this host without any effect.
type lister func(context.Context) ([]jvm.Process, error)

// Registry contains the only discoverer of java.plugin.
func Registry(apps *Applications, list lister) sd.Registry {
	return sd.NewRegistry(sd.NewDescriptor(
		discovererType,
		configSchema,
		// The discovery hides the reason of an error that comes from here.
		func(raw json.RawMessage) (json.RawMessage, error) { return bytes.Clone(raw), nil },
		func(raw json.RawMessage, info model.PipelineInfo) ([]model.Discoverer, error) {
			selected, err := newSelection(raw)
			if err != nil {
				// Nothing else reports it for a file.
				apps.log.Errorf("the service discovery %s has wrong settings: %v", info.Name, err)
				return nil, err
			}
			return []model.Discoverer{newDiscoverer(apps, list, selected, info.Name)}, nil
		},
	))
}

// discoverer brings the known applications to one pipeline.
type discoverer struct {
	apps     *Applications
	list     lister
	selected *selection
	source   string
}

func newDiscoverer(apps *Applications, list lister, selected *selection, pipeline string) *discoverer {
	return &discoverer{
		apps:     apps,
		list:     list,
		selected: selected,
		// Edited settings replace the jobs of the old ones at once only when both have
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
		if targets, ok := d.apps.targets(d.selected.loadOf); ok {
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

// Test reports why no application can be found, and patterns that look like a mistake.
func (d *discoverer) Test(ctx context.Context) error {
	processes, err := d.list(ctx)
	if err == nil {
		var names []string
		for _, p := range processes {
			// The name is empty when the JAR is not known.
			if p.Application.Name != "" {
				names = append(names, p.Application.Name)
			}
		}
		return d.selected.test(names)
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
