// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultPort is the port the driver dials for a host without one.
const defaultPort = 27017

// defaultSRVServiceName is the SRV service name the driver looks up when the
// URI sets none.
const defaultSRVServiceName = "mongodb"

// TargetIdentity names the monitored deployment for high availability by the
// hosts of its connection string: one host as its host and port, a seed list
// as the sorted list of its hosts, a mongodb+srv string as its SRV name and,
// when it is not the default, the service name the driver looks it up with.
// Credentials, the database and other options are not part of it, so jobs that
// list a replica set's members differently are different targets. A Unix
// socket or a local host is local to each Agent; a host that is not literal,
// such as a secret reference, declares nothing. A service name that holds a
// reference is kept as written.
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
	// As the driver reads it: user information ends at the first '@' and
	// holds no '/', and the host list ends at the path. A later '@', or
	// options without a path, make the URI invalid. A secret reference becomes
	// one value first, so the delimiters that count are outside references.
	if at := ownershipunit.IndexAnyOutsideReferences(rest, "@"); at >= 0 {
		if ownershipunit.IndexAnyOutsideReferences(rest[:at], "/") >= 0 {
			return ownershipunit.TargetIdentity{}, nil
		}
		rest = rest[at+1:]
	}
	var path string
	if end := ownershipunit.IndexAnyOutsideReferences(rest, "/?@"); end >= 0 {
		if rest[end] != '/' {
			return ownershipunit.TargetIdentity{}, nil
		}
		rest, path = rest[:end], rest[end:]
	}
	serviceName, ok := srvServiceName(path, srv)
	if !ok || (!srv && serviceName != "") {
		return ownershipunit.TargetIdentity{}, nil
	}

	if srv {
		host, err := unescape(rest)
		if err != nil {
			return ownershipunit.TargetIdentity{}, nil
		}
		identity, err := ownershipunit.AddressTarget(host, 0)
		if err != nil || identity.Input == nil {
			return identity, err
		}
		input := map[string]string{"srv": identity.Input[ownershipunit.InputHost]}
		if !ownershipunit.HasReference(serviceName) {
			serviceName = strings.ToLower(serviceName)
		}
		if serviceName != "" && serviceName != defaultSRVServiceName {
			input["srv_service"] = serviceName
		}
		return ownershipunit.TargetIdentity{
			Input: input,
		}, nil
	}

	var hosts []string
	var last ownershipunit.TargetIdentity
	for host := range ownershipunit.SplitOutsideReferences(rest, ",") {
		host, err := unescape(host)
		if err != nil {
			return ownershipunit.TargetIdentity{}, nil
		}
		if host == "" {
			continue
		}
		if strings.HasSuffix(host, ".sock") {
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
	if len(hosts) == 0 {
		return ownershipunit.TargetIdentity{}, nil
	}
	slices.Sort(hosts)
	if hosts = slices.Compact(hosts); len(hosts) == 1 {
		return last, nil
	}
	return ownershipunit.TargetIdentity{
		Input: map[string]string{"hosts": strings.Join(hosts, ",")},
	}, nil
}

// srvServiceName returns the srvServiceName option of the path and query of a
// URI, as the driver reads its options: pairs split on '&' and ';', each with
// a '=' and query-unescaped, the key in any case, the last setting winning,
// and a name of 1 to 62 characters. It reports false for options the driver
// rejects. A name that holds a secret reference is kept as written, since its
// length is known only once the reference resolves. A key that holds one may
// resolve to srvServiceName, so in an SRV URI it reports false too; the driver
// accepts srvServiceName only there, and no other option moves the hosts.
func srvServiceName(path string, srv bool) (name string, ok bool) {
	q := ownershipunit.IndexAnyOutsideReferences(path, "?")
	if q < 0 {
		return "", true
	}
	for pair := range ownershipunit.SplitOutsideReferences(path[q+1:], ";&") {
		if pair == "" {
			continue
		}
		eq := ownershipunit.IndexAnyOutsideReferences(pair, "=")
		if eq <= 0 {
			return "", false
		}
		key, err := unescape(pair[:eq])
		if err != nil {
			return "", false
		}
		value, err := unescape(pair[eq+1:])
		if err != nil {
			return "", false
		}
		switch {
		case ownershipunit.HasReference(key):
			if srv {
				return "", false
			}
		case strings.EqualFold(key, "srvServiceName"):
			if !ownershipunit.HasReference(value) && (len(value) < 1 || len(value) > 62) {
				return "", false
			}
			name = value
		}
	}
	return name, true
}

// unescape query-unescapes a part of the URI as the driver does. A part that
// holds a secret reference is kept as written: how it decodes is known only
// once the reference resolves.
func unescape(part string) (string, error) {
	if ownershipunit.HasReference(part) {
		return part, nil
	}
	return url.QueryUnescape(part)
}
