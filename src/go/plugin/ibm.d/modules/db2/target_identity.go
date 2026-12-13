// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package db2

import (
	"net"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// inputDatabase is the input key of the database a job connects to.
const inputDatabase = "database"

// TargetIdentity names the monitored database for high availability by the
// HOSTNAME, PORT and DATABASE keywords of its connection string. The database
// is part of the target because one instance serves several databases and the
// job's metrics belong to the one it connects to; DB2 folds its name to upper
// case. Credentials and other keywords are left out.
//
// A connection string without HOSTNAME names a data source or database alias
// that the client's catalog or ini files resolve on each Agent, to a local or
// a remote server; it declares nothing, as does one that does not parse, that
// repeats a keyword it reads, or whose host is a secret reference. A local
// host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		DSN string `yaml:"dsn"`
	}{DSN: c.Config.DSN}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	attrs, ok := odbcAttributes(cfg.DSN)
	if !ok {
		return ownershipunit.TargetIdentity{}, nil
	}
	host, hostOK := attrs.single("HOSTNAME")
	port, portOK := attrs.single("PORT")
	database, databaseOK := attrs.single("DATABASE")
	if !hostOK || !portOK || !databaseOK || host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	identity, err := ownershipunit.AddressTarget(net.JoinHostPort(host, port), 0)
	if err != nil || identity.Input == nil {
		return identity, err
	}
	identity.Input[inputDatabase] = strings.ToUpper(database)
	return identity, nil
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
