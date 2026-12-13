// SPDX-License-Identifier: GPL-3.0-or-later

package cato_networks

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored account for high availability by the host
// and port of the API URL and the account ID: the URL alone is the same for
// every Cato customer. An ID that is not literal, such as a secret reference,
// declares nothing.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URL string `yaml:"url"`
		ID  string `yaml:"account_id"`
	}{URL: c.URL, ID: c.AccountID}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	id := strings.TrimSpace(cfg.ID)
	if !ownershipunit.LiteralHost(id) {
		return ownershipunit.TargetIdentity{}, nil
	}
	identity, err := ownershipunit.URLTarget(cfg.URL, nil)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	identity.Input["account_id"] = id
	return identity, nil
}
