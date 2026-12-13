// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// ldapPorts are the ports an LDAP URL uses when it names none.
var ldapPorts = map[string]int{"ldap": 389, "ldaps": 636, "cldap": 389}

// TargetIdentity names the monitored server for high availability by the host
// and port of its URL. Credentials and the URL's other parts are not part of
// it. An ldapi URL reaches the server through a Unix socket, and an LDAP URL
// without a host the client's default host: both are local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URL string `yaml:"url"`
	}{URL: c.URL}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.URL)), "ldapi:") {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	if u, err := url.Parse(strings.TrimSpace(cfg.URL)); err == nil && u.Opaque == "" && u.Hostname() == "" {
		if _, ok := ldapPorts[u.Scheme]; ok {
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
		}
	}
	return ownershipunit.URLTarget(cfg.URL, ldapPorts)
}
