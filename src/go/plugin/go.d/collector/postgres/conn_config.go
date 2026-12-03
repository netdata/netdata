// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"errors"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A pgx parse error can contain the job DSN. This error can reach a Function caller.
var errTargetConfig = errors.New("cannot parse the PostgreSQL connection settings for the target database")

func (c *Collector) databaseConnConfig(database string) (*pgx.ConnConfig, error) {
	dsn := c.DSN
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		dsn = databaseURI(dsn, database)
	default:
		var ok bool
		dsn, ok = databaseKeywordDSN(dsn, database)
		if !ok {
			return nil, errTargetConfig
		}
	}

	// pgx resolves the passfile during parsing, using the last database setting in the DSN.
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errTargetConfig
	}
	return cfg, nil
}

func databaseURI(dsn, database string) string {
	_, spec, _ := strings.Cut(dsn, "://")
	// Like pgx, look for userinfo up to the path, allowing a '?' inside the credentials.
	if end := strings.IndexAny(spec, "@/"); end >= 0 && spec[end] == '@' {
		spec = spec[end+1:]
	}
	// Find the end of the host list without treating a bracketed IPv6 zone as a query.
	for spec != "" && spec[0] != '/' && spec[0] != '?' {
		if spec[0] == '[' {
			end := strings.IndexByte(spec, ']')
			if end < 0 {
				break // pgx reports the malformed host
			}
			spec = spec[end+1:]
		}
		end := strings.IndexAny(spec, ",/?")
		if end < 0 {
			spec = ""
			break
		}
		spec = spec[end:]
		if spec[0] == ',' {
			spec = spec[1:]
		}
	}
	_, query, hasQuery := strings.Cut(spec, "?")
	separator := "?"
	if hasQuery {
		separator = ""
		if query != "" && !strings.HasSuffix(query, "&") {
			separator = "&"
		}
	}
	// pgx uses libpq URI syntax, where '+' is literal and spaces are '%20'.
	return dsn + separator + "dbname=" + strings.ReplaceAll(url.QueryEscape(database), "+", "%20")
}

var keywordDSNEscaper = strings.NewReplacer(`\`, `\\`, "'", `\'`)

func databaseKeywordDSN(dsn, database string) (string, bool) {
	const space = " \t\n\r\v\f"
	// Find the final value boundary. An empty value or an unpaired terminal backslash
	// is valid at end of input but would absorb the appended parameter.
	rest := strings.TrimLeft(dsn, space)
	for rest != "" {
		key, value, ok := strings.Cut(rest, "=")
		key = strings.Trim(key, space)
		if !ok || key == "" || strings.ContainsAny(key, space) {
			return "", false
		}
		value = strings.TrimLeft(value, space)
		if value == "" {
			dsn += "''"
			break
		}

		quoted := value[0] == '\''
		end := 0
		if quoted {
			end++
		}
		for end < len(value) {
			if value[end] == '\\' {
				if end+1 == len(value) {
					if quoted {
						return "", false
					}
					dsn = strings.TrimSuffix(dsn, `\`)
					if end == 0 {
						dsn += "''"
					}
					end++
					break
				}
				end += 2
				continue
			}
			if quoted && value[end] == '\'' {
				quoted = false
				end++
				break
			}
			if !quoted && strings.IndexByte(space, value[end]) >= 0 {
				break
			}
			end++
		}
		if quoted {
			return "", false
		}
		rest = strings.TrimLeft(value[end:], space)
	}
	return dsn + " dbname='" + keywordDSNEscaper.Replace(database) + "'", true
}
