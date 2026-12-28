// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds all charts. The rpc and consensus groups describe one RPC service. Each service gets its own copy as
// a native template entry: a static template cannot put a label value into the context and the title of a chart.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

const (
	rpcChartFamily       = "svc operations"
	consensusChartFamily = "consensus operations"
)

const consensusService = "ConsensusService"

type chartGroups struct {
	namespace string
	static    []charttpl.Group
	rpc       charttpl.Group
	consensus charttpl.Group
}

func loadChartGroups() (chartGroups, error) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return chartGroups{}, err
	}
	groups := chartGroups{
		namespace: spec.ContextNamespace,
	}
	for _, group := range spec.Groups {
		switch group.Family {
		case rpcChartFamily:
			groups.rpc = group
		case consensusChartFamily:
			groups.consensus = group
		default:
			groups.static = append(groups.static, group)
		}
	}
	return groups, nil
}

// initCharts starts with the charts that do not depend on an RPC service.
func (c *Collector) initCharts() error {
	groups, err := loadChartGroups()
	if err != nil {
		return err
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: []chartengine.TemplateEntry{{
			ID:               "static",
			ContextNamespace: groups.namespace,
			Groups:           groups.static,
		}},
	})
	if err != nil {
		return err
	}
	c.charts, c.templates = groups, templates
	return nil
}

// addServiceCharts adds charts for the RPC services that have none. A service keeps them until the job stops.
func (c *Collector) addServiceCharts(services map[string]bool) error {
	var entries []chartengine.TemplateEntry
	for _, service := range slices.Sorted(maps.Keys(services)) {
		if !c.chartedServices[service] {
			entries = append(entries, c.charts.serviceTemplate(c.serverType, service))
		}
	}
	if len(entries) == 0 {
		return nil
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: append(c.templates.Entries(), entries...),
	})
	if err != nil {
		return fmt.Errorf("compile service charts: %w", err)
	}
	c.templates = templates
	maps.Copy(c.chartedServices, services)
	return nil
}

// serviceTemplate returns a copy of the charts for one RPC service of a master or a tablet server. The server and the
// service start the IDs, the contexts and the titles of the charts.
func (g chartGroups) serviceTemplate(serverType, service string) chartengine.TemplateEntry {
	group, name := g.rpc.Clone(), service
	if service == consensusService {
		group, name = g.consensus.Clone(), "Consensus"
	}
	idPrefix := serverType + "_" + strings.ToLower(name) + "_"
	titlePrefix := serverTitles[serverType] + " " + name + " "

	group.Family = serverType + " " + group.Family
	for i := range group.Charts {
		chart := &group.Charts[i]
		chart.ID = idPrefix + chart.ID
		chart.Context = idPrefix + chart.Context
		chart.Title = titlePrefix + chart.Title
		for j := range chart.Dimensions {
			chart.Dimensions[j].Selector += fmt.Sprintf("{service=%q}", service)
		}
	}
	return chartengine.TemplateEntry{
		ID:               "service_" + service,
		ContextNamespace: g.namespace,
		Groups:           []charttpl.Group{group},
	}
}
