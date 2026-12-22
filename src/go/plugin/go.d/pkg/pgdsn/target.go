// SPDX-License-Identifier: GPL-3.0-or-later

// Package pgdsn opens a PostgreSQL connection string without showing its
// password in errors, and reads the server it names for target identities, as
// libpq and pgx read it, without the I/O of a full parse: pgconn.ParseConfig
// reads service and password files and the environment.
package pgdsn

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// DefaultPort is the port a connection string without one uses.
const DefaultPort = "5432"

const space = " \t\n\r\v\f"

// Target declares the server of a URL (postgres://, postgresql://) or keyword
// DSN for high availability, as ownershipunit.AddressTarget declares a host
// and port. Credentials, the database and other parameters are not part of
// it.
//
// A DSN without a host, whose host is a Unix socket directory or a local
// host, is local to each Agent: without a host the driver uses its default
// socket or localhost. A DSN that does not parse, names several hosts, a
// hostaddr or a service (read from a file), or whose host is not literal,
// such as a secret reference, declares nothing.
//
// The driver also takes the host and port from the environment (PGHOST,
// PGPORT) and from a service file that PGSERVICE selects, for a key the DSN
// does not set. A DSN that leaves the host or port to them, while one of them
// is set, declares nothing: the server it reaches is not in the DSN. The
// variables are read, unlike the service file, because reading them is no I/O
// and the job's driver sees the same environment.
//
// A secret reference in a value is one value, so its spaces, quotes, '&' or
// '=' split nothing. A key that holds one, which could set the host, declares
// nothing.
func Target(dsn string) (ownershipunit.TargetIdentity, error) {
	settings, ok := parse(strings.TrimSpace(dsn))
	if !ok {
		return ownershipunit.TargetIdentity{}, nil
	}
	if settings["service"] != "" || settings["hostaddr"] != "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	if leftToEnvironment(settings, "host", "PGHOST") {
		return ownershipunit.TargetIdentity{}, nil
	}

	host, port := settings["host"], settings["port"]
	several := ownershipunit.IndexAnyOutsideReferences(host, ",") >= 0 ||
		ownershipunit.IndexAnyOutsideReferences(port, ",") >= 0
	if several {
		return ownershipunit.TargetIdentity{}, nil
	}
	if host == "" || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	// A local host is local whatever the port; a remote one needs the port.
	if leftToEnvironment(settings, "port", "PGPORT") {
		if _, err := ownershipunit.AddressTarget(host, 0); errors.Is(err, ownershipunit.ErrLocalTarget) {
			return ownershipunit.TargetIdentity{}, err
		}
		return ownershipunit.TargetIdentity{}, nil
	}
	if port == "" {
		port = DefaultPort
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(host, port), 0)
}

// leftToEnvironment reports whether the DSN does not set a key that the
// environment, or a service file PGSERVICE selects, can set. A key the DSN
// sets, even empty, takes precedence over both, as in pgx.
func leftToEnvironment(settings map[string]string, key, variable string) bool {
	if _, ok := settings[key]; ok {
		return false
	}
	return os.Getenv(variable) != "" || os.Getenv("PGSERVICE") != ""
}

// parse returns the host and port settings and those that select another
// server source (service, hostaddr).
func parse(dsn string) (map[string]string, bool) {
	if strings.IndexByte(dsn, 0) >= 0 {
		return nil, false
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return parseURL(dsn)
	}
	return parseKeywords(dsn)
}

// parseURL reads a URL DSN as pgx and libpq do: user information up to an '@'
// before the path, then a comma-separated list of host[:port] entries (an
// IPv6 host in brackets), then the path, then a query that may set any
// keyword. Hosts, ports and query pairs are percent-decoded as uriDecode
// does. Each delimiter counts only outside secret references, so a password
// written as a file, store or command reference, whose text holds '/', '&' or
// '=', stays one value.
func parseURL(dsn string) (map[string]string, bool) {
	p, ok := strings.CutPrefix(dsn, "postgresql://")
	if !ok {
		p, _ = strings.CutPrefix(dsn, "postgres://")
	}
	if i := ownershipunit.IndexAnyOutsideReferences(p, "@/"); i >= 0 && p[i] == '@' {
		p = p[i+1:]
	}

	var hosts, ports []string
	for {
		var host string
		if strings.HasPrefix(p, "[") {
			end := strings.IndexByte(p, ']')
			if end < 0 {
				return nil, false
			}
			host, p = p[1:end], p[end+1:]
			if p != "" && !strings.ContainsRune(":/?,", rune(p[0])) {
				return nil, false
			}
		} else {
			i := ownershipunit.IndexAnyOutsideReferences(p, ":/?,")
			if i < 0 {
				i = len(p)
			}
			host, p = p[:i], p[i:]
		}
		var port string
		if rest, ok := strings.CutPrefix(p, ":"); ok {
			i := ownershipunit.IndexAnyOutsideReferences(rest, "/?,")
			if i < 0 {
				i = len(rest)
			}
			port, p = rest[:i], rest[i:]
		}
		hosts, ports = append(hosts, host), append(ports, port)
		var more bool
		if p, more = strings.CutPrefix(p, ","); !more {
			break
		}
	}

	settings := map[string]string{}
	for key, list := range map[string][]string{"host": hosts, "port": ports} {
		value, ok := uriDecode(strings.Join(list, ","))
		if !ok {
			return nil, false
		}
		if strings.Trim(value, ",") != "" {
			settings[key] = value
		}
	}

	// The query: '&'-separated pairs with exactly one '=', each half
	// decoded; the last setting of a key wins.
	q := ownershipunit.IndexAnyOutsideReferences(p, "?")
	if q < 0 || q == len(p)-1 {
		return settings, true
	}
	for pair := range ownershipunit.SplitOutsideReferences(p[q+1:], "&") {
		eq := ownershipunit.IndexAnyOutsideReferences(pair, "=")
		if eq < 0 || ownershipunit.IndexAnyOutsideReferences(pair[eq+1:], "=") >= 0 {
			return nil, false
		}
		rawKey, rawValue := pair[:eq], pair[eq+1:]
		if ownershipunit.HasReference(rawKey) {
			return nil, false
		}
		key, okKey := uriDecode(rawKey)
		value, okValue := uriDecode(rawValue)
		if !okKey || !okValue {
			return nil, false
		}
		switch key {
		case "host", "port", "service", "hostaddr":
			settings[key] = value
		}
	}
	return settings, true
}

// uriDecode decodes a URI component as pgx and libpq do: '%' and two hex
// digits, %00 refused, leading and trailing spaces skipped, inner spaces
// refused, and '+' kept as is. A component that holds a secret reference is
// kept as written: how it decodes is known only once the reference resolves.
func uriDecode(raw string) (string, bool) {
	raw = strings.Trim(raw, " ")
	if ownershipunit.HasReference(raw) {
		return raw, true
	}
	if strings.Contains(raw, " ") {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' {
			b.WriteByte(raw[i])
			continue
		}
		if i+2 >= len(raw) {
			return "", false
		}
		c, err := strconv.ParseUint(raw[i+1:i+3], 16, 8)
		if err != nil || c == 0 {
			return "", false
		}
		b.WriteByte(byte(c))
		i += 2
	}
	return b.String(), true
}

// parseKeywords reads a keyword DSN: key = value pairs separated by spaces,
// a value either single-quoted or up to the next space, with backslash
// escapes. The last setting of a key wins. A secret reference in a value is
// copied whole: the resolver replaces it before the driver reads the DSN, so
// a space, quote or backslash inside it, such as in a command line, ends
// nothing and escapes nothing.
func parseKeywords(dsn string) (map[string]string, bool) {
	settings := map[string]string{}
	s := strings.TrimLeft(dsn, space)
	for s != "" {
		eq := ownershipunit.IndexAnyOutsideReferences(s, "=")
		if eq < 0 {
			return nil, false
		}
		key := strings.Trim(s[:eq], space)
		if key == "" || strings.ContainsAny(key, space) || ownershipunit.HasReference(key) {
			return nil, false
		}
		s = strings.TrimLeft(s[eq+1:], space)

		var value strings.Builder
		quoted := strings.HasPrefix(s, "'")
		if quoted {
			s = s[1:]
		}
		stops := `\` + space
		if quoted {
			stops = `\'`
		}
		closed := !quoted
		i := 0
		for i < len(s) {
			j := ownershipunit.IndexAnyOutsideReferences(s[i:], stops)
			if j < 0 {
				value.WriteString(s[i:])
				i = len(s)
				break
			}
			value.WriteString(s[i : i+j])
			i += j
			if s[i] == '\\' {
				// The resolver replaces a reference before libpq reads the
				// escape, which then applies to the resolved text: the
				// reference is copied whole.
				if startsWithReference(s[i+1:]) {
					value.WriteByte('\\')
					i++
					continue
				}
				if i+1 < len(s) {
					value.WriteByte(s[i+1])
					i++
				}
				i++
				continue
			}
			// An unescaped quote closes a quoted value; a space ends an
			// unquoted one.
			if quoted {
				closed = true
				i++
			}
			break
		}
		if !closed {
			return nil, false
		}
		settings[key] = value.String()
		s = strings.TrimLeft(s[i:], space)
	}
	return settings, true
}

// startsWithReference reports whether s begins with a secret reference: its
// leading '$' is then inside the reference, where IndexAnyOutsideReferences
// does not look.
func startsWithReference(s string) bool {
	return strings.HasPrefix(s, "${") && ownershipunit.IndexAnyOutsideReferences(s, "$") != 0
}
