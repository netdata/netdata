// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package as400

import (
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// defaultDatabaseServerPort is the IBM i database host server port, which the
// collector uses when the configuration names no port.
const defaultDatabaseServerPort = 8471

// TargetIdentity names the monitored IBM i system for high availability by
// the host and port the collector connects to. A dsn, when set, replaces the
// other connection options, as Init does: its SYSTEM and PORT keywords name
// the system. Otherwise hostname and port do. A port that is omitted or 0 is
// the database host server port, which the collector then leaves out of the
// connection string. The library list (database) and credentials select no
// other system and are left out.
//
// A dsn without SYSTEM names a data source that an ini file resolves on each
// Agent; it declares nothing, as does one that does not parse, that repeats a
// keyword it reads, or whose host is a secret reference. A local host is
// local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN      string `yaml:"dsn"`
		Hostname string `yaml:"hostname"`
		Port     string `yaml:"port"`
	}{DSN: c.Config.DSN, Hostname: c.Config.Hostname, Port: strconv.Itoa(c.Config.Port)}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	host, port := strings.TrimSpace(cfg.Hostname), strings.TrimSpace(cfg.Port)
	if strings.TrimSpace(cfg.DSN) != "" {
		attrs, ok := odbcAttributes(cfg.DSN)
		if !ok {
			return ownershipunit.TargetIdentity{}, nil
		}
		var hostOK, portOK bool
		host, hostOK = attrs.single("SYSTEM")
		port, portOK = attrs.single("PORT")
		if !hostOK || !portOK {
			return ownershipunit.TargetIdentity{}, nil
		}
	}
	if host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	if n, err := strconv.ParseUint(port, 10, 16); err == nil && n == 0 {
		port = ""
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(host, port), defaultDatabaseServerPort)
}

// odbcAttrs are the attributes of an ODBC connection string by upper-case
// keyword, each with every value it was given.
type odbcAttrs map[string][]string

// single returns the value of a keyword given at most once, "" when it is
// absent, and false when it repeats: drivers disagree on which value wins.
func (a odbcAttrs) single(keyword string) (string, bool) {
	switch values := a[keyword]; len(values) {
	case 0:
		return "", true
	case 1:
		return values[0], true
	default:
		return "", false
	}
}

// odbcAttributes parses an ODBC connection string: "keyword=value" pairs
// separated by ';', keywords ignoring case and surrounding spaces trimmed, and
// a value in braces kept as written, holding ';' and "}}" for '}'. It reports
// false for an unterminated brace.
func odbcAttributes(dsn string) (odbcAttrs, bool) {
	attrs := odbcAttrs{}
	for rest := dsn; rest != ""; {
		var pair string
		pair, rest, _ = strings.Cut(rest, ";")
		keyword, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if braced, ok := strings.CutPrefix(strings.TrimLeft(value, " \t"), "{"); ok {
			var closed bool
			if value, rest, closed = cutBraced(braced + ";" + rest); !closed {
				return nil, false
			}
		} else {
			value = strings.TrimSpace(value)
		}
		keyword = strings.ToUpper(strings.TrimSpace(keyword))
		attrs[keyword] = append(attrs[keyword], value)
	}
	return attrs, true
}

// cutBraced returns the value of a braced text up to its closing brace and
// the text after the ';' that follows it.
func cutBraced(text string) (value, rest string, closed bool) {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '}' {
			b.WriteByte(text[i])
			continue
		}
		if i+1 < len(text) && text[i+1] == '}' {
			b.WriteByte('}')
			i++
			continue
		}
		_, rest, _ = strings.Cut(text[i+1:], ";")
		return b.String(), rest, true
	}
	return "", "", false
}
