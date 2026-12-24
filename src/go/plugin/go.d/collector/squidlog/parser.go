// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

// nativeFormat is the default access log format of Squid:
//
//	logformat squid %ts.%03tu %6tr %>a %Ss/%03>Hs %<st %rm %ru %[un %Sh/%<a %mt
//
// The skipped fields are the time, the URL and the user name.
const nativeFormat = "- $resp_time $client_address $result_code $resp_size $req_method - - $hierarchy $mime_type"

func (c *Collector) openLog() error {
	c.closeLog()

	file, err := logs.Open(c.Path, c.ExcludePath, c.Logger)
	if err != nil {
		if errors.Is(err, logs.ErrNoMatchedFile) {
			return fmt.Errorf("open log: %w (path '%s', exclude_path '%s')", err, c.Path, c.ExcludePath)
		}
		return fmt.Errorf("open log: %w", err)
	}
	c.Debugf("reading log file '%s'", file.CurrentFilename())
	c.file = file
	return nil
}

func (c *Collector) closeLog() {
	if c.file != nil {
		_ = c.file.Close()
	}
}

// initParser creates the parser and tests it on the last lines of the log. It leaves the first line that fits in c.line.
func (c *Collector) initParser() error {
	c.Debug("starting parser creating")

	const sampleLines = 100

	parser, err := logs.NewParser(c.ParserConfig, c.file)
	if err != nil {
		return fmt.Errorf("create parser (log_type '%s'): %w", c.LogType, err)
	}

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
		if lastErr = c.parseSample(parser, line); lastErr == nil {
			c.parser = parser
			return nil
		}
		c.Debugf("line %d of the last %d: %v", i+1, len(lines), lastErr)
	}
	if lastErr == nil {
		return fmt.Errorf("cannot check the format of '%s': the log is empty", file)
	}
	return fmt.Errorf("cannot parse the last lines of '%s' (log_type '%s'): %w", file, c.LogType, lastErr)
}

func (c *Collector) parseSample(parser logs.Parser, line string) error {
	c.line.reset()
	if err := parser.Parse([]byte(line), c.line); err != nil {
		return fmt.Errorf("failed to parse line: %w", err)
	}
	if err := c.line.verify(); err != nil {
		return fmt.Errorf("failed to verify line: %w", err)
	}
	return nil
}

// checkCSVFormatField tells the CSV parser which fields of the format to read. A field can start with `$` or `%`.
func checkCSVFormatField(field string) (name string, offset int, valid bool) {
	name = strings.TrimLeft(field, "$%")
	if !isKnownField(name) {
		return "", 0, false
	}
	return name, 0, true
}
