// SPDX-License-Identifier: GPL-3.0-or-later

package vsphere

import (
	"regexp"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// schemePrefix is the scheme test of the vSphere SOAP client (soap.ParseURL),
// which adds https:// to a URL that has no scheme.
var schemePrefix = regexp.MustCompile(`^\w+://`)

// TargetIdentity names the monitored server for high availability by the host
// and port of its URL, read as the SOAP client reads it: without a scheme it
// is https. Credentials, path and query are not part of it.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URL string `yaml:"url"`
	}{URL: c.URL}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if cfg.URL != "" && !schemePrefix.MatchString(cfg.URL) {
		cfg.URL = "https://" + cfg.URL
	}
	return ownershipunit.URLTarget(cfg.URL, nil)
}
