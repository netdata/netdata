// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package jmx

import (
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// jmxServicePrefix starts every JMX service URL; Java matches it ignoring
// case.
const jmxServicePrefix = "service:jmx:"

// jmxDefaultPorts are the ports of JNDI URLs that name none: rmi is the RMI
// registry's.
var jmxDefaultPorts = map[string]int{"rmi": 1099}

// TargetIdentity names the monitored server for high availability by the host
// and port that jmx_url makes the JMX client contact. jmx_url is a JMX
// service URL, "service:jmx:<protocol>://[host[:port]][path]":
//
//   - A "/jndi/<scheme>://host:port/..." path names the naming service the
//     client looks the connector up in, as in
//     "service:jmx:rmi:///jndi/rmi://host:1099/jmxrmi". An rmi naming URL
//     without a host names the local registry.
//   - Otherwise the URL's own host and port do, as in
//     "service:jmx:iiop://host:2809/jndi/JMXConnector" or
//     "service:jmx:rest://host:9443/IBMJMXConnectorREST".
//
// A URL that holds its server elsewhere, such as an encoded stub, or that
// does not parse, such as a secret reference, declares nothing. A local host
// is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		JMXURL string `yaml:"jmx_url"`
	}{JMXURL: c.Config.JMXURL}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return jmxServiceTarget(cfg.JMXURL)
}

func jmxServiceTarget(raw string) (ownershipunit.TargetIdentity, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) < len(jmxServicePrefix) || !strings.EqualFold(raw[:len(jmxServicePrefix)], jmxServicePrefix) {
		return ownershipunit.TargetIdentity{}, nil
	}
	protocol, sap, ok := strings.Cut(raw[len(jmxServicePrefix):], ":")
	authority, found := strings.CutPrefix(sap, "//")
	if !ok || !found || protocol == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	var path string
	if i := strings.IndexAny(authority, "/;"); i >= 0 {
		authority, path = authority[:i], authority[i:]
	}

	if name, ok := strings.CutPrefix(path, "/jndi/"); ok && hasURLScheme(name) {
		return jndiTarget(name)
	}
	if authority == "" || strings.HasPrefix(path, "/stub/") || strings.HasPrefix(path, "/ior/") {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.URLTarget(strings.ToLower(protocol)+"://"+authority, nil)
}

// jndiTarget declares the naming service of a JNDI URL, such as
// "rmi://host:1099/jmxrmi".
func jndiTarget(name string) (ownershipunit.TargetIdentity, error) {
	u, err := url.Parse(name)
	if err == nil && u.Scheme == "rmi" && u.Opaque == "" && u.Hostname() == "" {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	return ownershipunit.URLTarget(name, jmxDefaultPorts)
}

// hasURLScheme reports whether a JNDI name is a URL, "<scheme>:...", rather
// than a name the client's naming configuration resolves.
func hasURLScheme(name string) bool {
	scheme, _, ok := strings.Cut(name, ":")
	if !ok || scheme == "" {
		return false
	}
	for i, r := range scheme {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !letter && (i == 0 || !(r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.')) {
			return false
		}
	}
	return true
}
