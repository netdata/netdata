// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package mp

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored server for high availability by the host
// and port of the URL the collector scrapes: metrics_endpoint when it is an
// absolute URL, which replaces url, else url. A metrics_endpoint holding a
// secret reference may resolve to an absolute URL, so it declares nothing. A
// local host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URL             string `yaml:"url"`
		MetricsEndpoint string `yaml:"metrics_endpoint"`
	}{URL: c.Config.URL, MetricsEndpoint: c.Config.MetricsEndpoint}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	target := cfg.URL
	endpoint := strings.TrimSpace(cfg.MetricsEndpoint)
	switch {
	case strings.HasPrefix(endpoint, "http://"), strings.HasPrefix(endpoint, "https://"):
		target = endpoint
	case strings.Contains(endpoint, "${"):
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.URLTarget(target, nil)
}
