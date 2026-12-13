// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// ErrLocalTarget is returned by a target identity declaration when the
// configured target is local to each Agent: a loopback or unspecified
// address, localhost, a Unix socket or a file. Agents that share the job
// would then hold one unit for a different service each. A job with a manual
// name ignores declaration errors, so naming the unit shares it anyway. The
// message quotes no configured value.
var ErrLocalTarget = errors.New("the job's target is local to each Agent (localhost, a loopback address, " +
	"a socket or a file), so Agents cannot share it by its target; set " + OptionKey + ".name to share it")

// Endpoint input keys.
const (
	InputHost = "host"
	InputPort = "port"
)

// urlDefaultPorts are the ports a URL of these schemes uses when it names
// none.
var urlDefaultPorts = map[string]int{
	"http":  80,
	"https": 443,
}

// URLTarget declares the target of a job configured by a URL as written: the
// host and port it connects to. The host is canonical (an unmapped IP
// address, or a lowercase name without the trailing dot) and the port is the
// explicit one, else the scheme's default: http 80, https 443, and the
// entries of defaultPorts, which add schemes or replace those two. A scheme
// with no default leaves the port empty. The scheme, user information, path,
// query and fragment are left out: they do not name another server, and user
// information and queries can hold credentials.
//
// A URL that does not parse, names no host or a host that is not literal
// (LiteralHost), such as a secret reference, declares nothing: the job falls
// back to its name. A unix or file URL, or a local host, returns
// ErrLocalTarget.
func URLTarget(raw string, defaultPorts map[string]int) (TargetIdentity, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return TargetIdentity{}, nil
	}
	switch u.Scheme {
	case "unix", "file":
		return TargetIdentity{}, ErrLocalTarget
	}
	host := u.Hostname()
	if u.Opaque != "" || !LiteralHost(host) {
		return TargetIdentity{}, nil
	}

	port := u.Port()
	if port == "" {
		def, ok := defaultPorts[u.Scheme]
		if !ok {
			def = urlDefaultPorts[u.Scheme]
		}
		if def > 0 {
			port = strconv.Itoa(def)
		}
	}
	return endpointTarget(host, port)
}

// AddressTarget declares the target of a job configured by a "host:port"
// address as written. The host is canonical as in URLTarget; an address
// without a port, such as a host name or an IPv6 address with or without
// brackets, uses defaultPort, or no port when that is 0.
//
// An address that does not parse, or whose host is not literal (LiteralHost)
// or whose port is not a number, such as a secret reference, declares
// nothing: the job falls back to its name. A Unix socket path ("/path" or
// "unix:..."), or a local host, returns ErrLocalTarget.
func AddressTarget(address string, defaultPort int) (TargetIdentity, error) {
	address = strings.TrimSpace(address)
	if strings.HasPrefix(address, "/") || strings.HasPrefix(address, "unix:") {
		return TargetIdentity{}, ErrLocalTarget
	}

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		// No port: a host name or an IPv6 address, bare or in brackets.
		// LiteralHost rejects anything else.
		host, port = address, ""
		if inner, ok := strings.CutPrefix(address, "["); ok {
			if host, ok = strings.CutSuffix(inner, "]"); !ok {
				return TargetIdentity{}, nil
			}
		}
	}
	if port == "" && defaultPort > 0 {
		port = strconv.Itoa(defaultPort)
	}
	if !LiteralHost(host) {
		return TargetIdentity{}, nil
	}
	return endpointTarget(host, port)
}

// endpointTarget returns the identity of a literal host and a port, or
// ErrLocalTarget for a local host.
func endpointTarget(host, port string) (TargetIdentity, error) {
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return TargetIdentity{}, nil
		}
		port = strconv.FormatUint(n, 10)
	}
	host = canonicalHost(host)
	if localHost(host) {
		return TargetIdentity{}, ErrLocalTarget
	}
	return TargetIdentity{
		Input: map[string]string{InputHost: host, InputPort: port},
	}, nil
}

// canonicalHost returns one spelling per literal host: an unmapped IP
// address, or a lowercase host name without the trailing dot.
func canonicalHost(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// localHost reports whether a canonical host names the Agent's own machine.
func localHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}
