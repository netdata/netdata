// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultPort is the port the driver dials for a host without one.
const defaultPort = 27017

// TargetIdentity names the monitored deployment for high availability by the
// hosts of its connection string: one host as its host and port, a seed list
// as the sorted list of its hosts, a mongodb+srv string as its SRV name.
// Credentials, the database and options are not part of it, so jobs that
// list a replica set's members differently are different targets. A Unix
// socket or a local host is local to each Agent; a host that is not literal,
// such as a secret reference, declares nothing.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URI string `yaml:"uri"`
	}{URI: c.URI}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}

	uri := strings.TrimSpace(cfg.URI)
	rest, srv := strings.CutPrefix(uri, "mongodb+srv://")
	if !srv {
		var ok bool
		if rest, ok = strings.CutPrefix(uri, "mongodb://"); !ok {
			return ownershipunit.TargetIdentity{}, nil
		}
	}
	// The host list ends at the path or the options; user information ends
	// at its last '@' before them.
	if end := strings.IndexAny(rest, "/?"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}

	if srv {
		identity, err := ownershipunit.AddressTarget(rest, 0)
		if err != nil || identity.Input == nil {
			return identity, err
		}
		return ownershipunit.TargetIdentity{Input: map[string]string{"srv": identity.Input[ownershipunit.InputHost]}}, nil
	}

	var hosts []string
	var last ownershipunit.TargetIdentity
	for _, host := range strings.Split(rest, ",") {
		if decoded, err := url.PathUnescape(host); err == nil && strings.HasSuffix(decoded, ".sock") {
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
		}
		identity, err := ownershipunit.AddressTarget(host, defaultPort)
		if err != nil || identity.Input == nil {
			return ownershipunit.TargetIdentity{}, err
		}
		last = identity
		input := identity.Input
		hosts = append(hosts, net.JoinHostPort(input[ownershipunit.InputHost], input[ownershipunit.InputPort]))
	}
	slices.Sort(hosts)
	if hosts = slices.Compact(hosts); len(hosts) == 1 {
		return last, nil
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{"hosts": strings.Join(hosts, ",")}}, nil
}
