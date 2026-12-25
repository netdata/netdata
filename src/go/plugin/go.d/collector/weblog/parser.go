// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

/*
Default apache log format:
 - "%v:%p %h %l %u %t \"%r\" %>s %O \"%{Referer}i\" \"%{User-Agent}i\"" vhost_combined
 - "%h %l %u %t \"%r\" %>s %O \"%{Referer}i\" \"%{User-Agent}i\"" combined
 - "%h %l %u %t \"%r\" %>s %O" common
 - "%h %l %u %t \"%r\" %>s %b \"%{Referer}i\" \"%{User-agent}i\" %I %O" Combined I/O (https://httpd.apache.org/docs/2.4/mod/mod_logio.html)

Default nginx log format:
 - '$remote_addr - $remote_user [$time_local] '
   '"$request" $status $body_bytes_sent '
   '"$http_referer" "$http_user_agent"' combined

Netdata recommends:
 Nginx:
  - '$remote_addr - $remote_user [$time_local] '
    '"$request" $status $body_bytes_sent '
    '$request_length $request_time $upstream_response_time '
    '"$http_referer" "$http_user_agent"'

 Apache:
  - "%h %l %u %t \"%r\" %>s %B %I %D \"%{Referer}i\" \"%{User-Agent}i\""
*/

var (
	csvCommon       = `                   $remote_addr - - [$time_local] "$request" $status $body_bytes_sent`
	csvCustom1      = `                   $remote_addr - - [$time_local] "$request" $status $body_bytes_sent     $request_length $request_time`
	csvCustom2      = `                   $remote_addr - - [$time_local] "$request" $status $body_bytes_sent     $request_length $request_time $upstream_response_time`
	csvCustom3      = `                   $remote_addr - - [$time_local] "$request" $status $body_bytes_sent - - $request_length $request_time`
	csvCustom4      = `                   $remote_addr - - [$time_local] "$request" $status $body_bytes_sent - - $request_length $request_time $upstream_response_time`
	csvVhostCommon  = `$host:$server_port $remote_addr - - [$time_local] "$request" $status $body_bytes_sent`
	csvVhostCustom1 = `$host:$server_port $remote_addr - - [$time_local] "$request" $status $body_bytes_sent     $request_length $request_time`
	csvVhostCustom2 = `$host:$server_port $remote_addr - - [$time_local] "$request" $status $body_bytes_sent     $request_length $request_time $upstream_response_time`
	csvVhostCustom3 = `$host:$server_port $remote_addr - - [$time_local] "$request" $status $body_bytes_sent - - $request_length $request_time`
	csvVhostCustom4 = `$host:$server_port $remote_addr - - [$time_local] "$request" $status $body_bytes_sent - - $request_length $request_time $upstream_response_time`

	guessOrder = []string{
		csvVhostCustom4,
		csvVhostCustom3,
		csvVhostCustom2,
		csvVhostCustom1,
		csvVhostCommon,
		csvCustom4,
		csvCustom3,
		csvCustom2,
		csvCustom1,
		csvCommon,
	}
)

func cleanCSVFormat(format string) string       { return strings.Join(strings.Fields(format), " ") }
func cleanApacheLogFormat(format string) string { return strings.ReplaceAll(format, `\`, "") }

const (
	typeAuto = "auto"
)

var (
	reLTSV = regexp.MustCompile(`^[a-zA-Z0-9]+:[^\t]*(\t[a-zA-Z0-9]+:[^\t]*)*$`)
	reJSON = regexp.MustCompile(`^[[:space:]]*{.*}[[:space:]]*$`)
)

// detectParser looks for a line that it can parse among the last ones of the log. It sets the parser, and leaves the
// parsed line in c.line.
func (c *Collector) detectParser() error {
	c.Debug("starting parser creating")

	const sampleLines = 100

	file := c.file.CurrentFilename()
	lines, err := logs.ReadLastLines(file, sampleLines)
	if err != nil {
		return fmt.Errorf("read the last lines of '%s': %w", file, err)
	}

	var lastErr error
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if lastErr = c.tryParser([]byte(line)); lastErr == nil {
			return nil
		}
		c.Debugf("line %d of the last %d: %v", i+1, len(lines), lastErr)
	}
	if lastErr == nil {
		return fmt.Errorf("cannot detect the format of '%s': the log is empty", file)
	}
	return fmt.Errorf("cannot parse the last lines of '%s' (log_type '%s'): %w", file, c.LogType, lastErr)
}

func (c *Collector) tryParser(record []byte) error {
	parser, err := c.newParser(record)
	if err != nil {
		return fmt.Errorf("failed to create parser: %w", err)
	}
	c.line.reset()
	if err := parser.Parse(record, c.line); err != nil {
		return fmt.Errorf("failed to parse line: %w", err)
	}
	if err := c.line.verify(); err != nil {
		return fmt.Errorf("failed to verify line: %w", err)
	}
	c.parser = parser
	return nil
}

func (c *Collector) newParser(record []byte) (logs.Parser, error) {
	if c.LogType == typeAuto {
		return c.guessParser(record)
	}
	cfg := c.ParserConfig
	cfg.CSV.Format = cleanApacheLogFormat(cfg.CSV.Format)
	return logs.NewParser(cfg, c.file)
}

func (c *Collector) guessParser(record []byte) (logs.Parser, error) {
	if reLTSV.Match(record) {
		c.Debug("log type is LTSV")
		return logs.NewLTSVParser(c.LTSV, c.file)
	}
	if reJSON.Match(record) {
		c.Debug("log type is JSON")
		return logs.NewJSONParser(c.JSON, c.file)
	}
	c.Debug("log type is CSV")
	return c.guessCSVParser(record)
}

func (c *Collector) guessCSVParser(record []byte) (logs.Parser, error) {
	for _, format := range guessOrder {
		cfg := c.CSV
		cfg.Format = cleanCSVFormat(format)
		c.Debugf("trying format: '%s'", cfg.Format)

		parser, err := logs.NewCSVParser(cfg, c.file)
		if err != nil {
			return nil, err
		}

		line := newEmptyLogLine()
		if err := parser.Parse(record, line); err != nil {
			c.Debug("parse: ", err)
			continue
		}

		if err := line.verify(); err != nil {
			c.Debug("verify: ", err)
			continue
		}
		return parser, nil
	}
	return nil, errors.New("cannot auto-detect log format, use custom log format")
}

func checkCSVFormatField(field string) (newName string, offset int, valid bool) {
	if isTimeField(field) {
		return "", 1, false
	}
	if !isFieldValid(field) {
		return "", 0, false
	}
	// remove `$` and `%` to have same field names with regexp parser,
	// these symbols aren't allowed in sub exp names
	return field[1:], 0, true
}

func isTimeField(field string) bool {
	return field == "[$time_local]" || field == "$time_local" || field == "%t"
}

func isFieldValid(field string) bool {
	return len(field) > 1 && (isNginxField(field) || isApacheField(field))
}
func isNginxField(field string) bool {
	return strings.HasPrefix(field, "$")
}

func isApacheField(field string) bool {
	return strings.HasPrefix(field, "%")
}
