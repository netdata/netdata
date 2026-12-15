// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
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
// ErrLocalTarget, also when the rest of the URL does not parse, such as a
// port written as a secret reference.
func URLTarget(raw string, defaultPorts map[string]int) (TargetIdentity, error) {
	raw = strings.TrimSpace(raw)
	// The scheme is read before parsing, so that a socket or file URL whose
	// path is a reference, which does not parse, is still local.
	scheme, _, _ := strings.Cut(raw, ":")
	if strings.EqualFold(scheme, "unix") || strings.EqualFold(scheme, "file") {
		return TargetIdentity{}, ErrLocalTarget
	}
	u, err := url.Parse(raw)
	if err != nil {
		if unparsedLocal(urlAuthority(raw)) {
			return TargetIdentity{}, ErrLocalTarget
		}
		return TargetIdentity{}, nil
	}
	host := u.Hostname()
	if u.Host != "" && host == "" {
		// An authority with a port and no host, such as "http://:8080", dials
		// the local machine.
		return TargetIdentity{}, ErrLocalTarget
	}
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

// TargetFromURLKey declares the target of a collector whose endpoint is the
// URL under its top-level "url" key, as URLTarget does. It decodes only that
// key; defaultURL is the collector's default, which a job that omits the key
// uses.
func TargetFromURLKey(
	decode func(into any) error,
	defaultURL string,
	defaultPorts map[string]int,
) (TargetIdentity, error) {
	cfg := struct {
		URL string `yaml:"url"`
	}{URL: defaultURL}
	if err := decode(&cfg); err != nil {
		return TargetIdentity{}, err
	}
	return URLTarget(cfg.URL, defaultPorts)
}

// AddressTarget declares the target of a job configured by a "host:port"
// address as written, optionally prefixed with "tcp://" or "udp://" as the
// go.d socket helper accepts. The host is canonical as in URLTarget; an
// address without a port, such as a host name or an IPv6 address with or
// without brackets, uses defaultPort, or no port when that is 0.
//
// An address that does not parse, or whose host is not literal (LiteralHost)
// or whose port is not a number, such as a secret reference, declares
// nothing: the job falls back to its name. A Unix socket path ("/path" or
// "unix:..."), or a local host whatever its port, returns ErrLocalTarget.
func AddressTarget(address string, defaultPort int) (TargetIdentity, error) {
	address = strings.TrimSpace(address)
	if strings.HasPrefix(address, "/") || strings.HasPrefix(address, "unix:") {
		return TargetIdentity{}, ErrLocalTarget
	}
	for _, network := range []string{"tcp://", "udp://"} {
		address = strings.TrimPrefix(address, network)
	}

	host, port, err := net.SplitHostPort(address)
	if err == nil && host == "" {
		// ":port" dials the local machine.
		return TargetIdentity{}, ErrLocalTarget
	}
	if err != nil && unparsedLocal(address) {
		return TargetIdentity{}, ErrLocalTarget
	}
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

// TargetFromAddressKey declares the target of a collector whose endpoint is
// the address under its top-level "address" key, as AddressTarget does. It
// decodes only that key; defaultAddress is the collector's default, which a
// job that omits the key uses.
func TargetFromAddressKey(decode func(into any) error, defaultAddress string, defaultPort int) (TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
	}{Address: defaultAddress}
	if err := decode(&cfg); err != nil {
		return TargetIdentity{}, err
	}
	return AddressTarget(cfg.Address, defaultPort)
}

// endpointTarget returns the identity of a literal host and a port, or
// ErrLocalTarget for a local host. The host is checked first: a local host
// with a port that is not a number is still local.
func endpointTarget(host, port string) (TargetIdentity, error) {
	host = canonicalHost(host)
	if localHost(host) {
		return TargetIdentity{}, ErrLocalTarget
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return TargetIdentity{}, nil
		}
		port = strconv.FormatUint(n, 10)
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

// loopbackNames are the loopback host names that common Linux distributions
// put in /etc/hosts.
var loopbackNames = []string{
	"localhost.localdomain",
	"localhost4",
	"localhost4.localdomain4",
	"localhost6",
	"localhost6.localdomain6",
	"ip6-localhost",
	"ip6-loopback",
}

// localHost reports whether a canonical host names the Agent's own machine.
func localHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || slices.Contains(loopbackNames, host)
}

// isLocalHost reports whether a host as written is literal and local.
func isLocalHost(host string) bool { return LiteralHost(host) && localHost(canonicalHost(host)) }

// urlAuthority returns the "host:port" part of a URL that url.Parse rejects,
// read leniently from its authority, or "" when it has none.
func urlAuthority(raw string) string {
	_, authority, ok := strings.Cut(raw, "://")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	return authority
}

// unparsedLocal reports whether a "host:port" text that does not parse, such
// as one whose port is a secret reference, names the local machine: its host
// is local, or it is empty before a port part (":port"). A text starting with
// "::" is an unbracketed IPv6 address, not an empty host.
func unparsedLocal(hostPort string) bool {
	emptyHost := strings.HasPrefix(hostPort, ":") && !strings.HasPrefix(hostPort, "::")
	return emptyHost || isLocalHost(leadingHost(hostPort))
}

// leadingHost returns the host that starts a "host:port" text read
// leniently: the bracketed part, else the text before the first ':'. A port
// that is a secret reference holds ':' itself, which net.SplitHostPort
// rejects.
func leadingHost(hostPort string) string {
	if inner, ok := strings.CutPrefix(hostPort, "["); ok {
		host, _, _ := strings.Cut(inner, "]")
		return host
	}
	host, _, _ := strings.Cut(hostPort, ":")
	return host
}
