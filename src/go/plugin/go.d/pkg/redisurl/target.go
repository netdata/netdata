// SPDX-License-Identifier: GPL-3.0-or-later

// Package redisurl reads the server a redis URL names, as redis.ParseURL reads
// it, for target identities.
package redisurl

import (
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultPorts are the ports a redis URL uses when it names none, as
// redis.ParseURL sets them.
var defaultPorts = map[string]int{"redis": 6379, "rediss": 6379}

// Target declares the server of a redis URL for high availability by its host
// and port, as ownershipunit.URLTarget declares a URL. Credentials and the
// database are not part of it. A unix URL, or a redis URL without a host,
// which the client reads as localhost, is local to each Agent.
func Target(address string) (ownershipunit.TargetIdentity, error) {
	address = strings.TrimSpace(address)
	if u, err := url.Parse(address); err == nil && u.Opaque == "" && u.Hostname() == "" {
		if _, ok := defaultPorts[u.Scheme]; ok {
			return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
		}
	}
	return ownershipunit.URLTarget(address, defaultPorts)
}
