// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/logger"
)

// logBridge passes memberlist's log lines to the plugin logger. memberlist prefixes each line with its level:
// errors and warnings are rate limited per message start, everything else is debug.
type logBridge struct {
	log *logger.Logger
}

func (b *logBridge) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))
	level, msg := splitLevel(line)
	switch level {
	case "ERR", "ERROR", "WARN":
		b.log.Limit("ha-memberlist:"+limitKey(msg), 1, logLimitWindow).Warningf("peer membership: %s", msg)
	default:
		b.log.Debugf("peer membership: %s", msg)
	}
	return len(p), nil
}

// splitLevel splits "[LEVEL] text" into its level and text.
func splitLevel(line string) (string, string) {
	rest, ok := strings.CutPrefix(line, "[")
	if !ok {
		return "", line
	}
	level, msg, ok := strings.Cut(rest, "] ")
	if !ok {
		return "", line
	}
	return level, strings.TrimPrefix(msg, "memberlist: ")
}

// limitKey groups messages that differ only in their details, such as addresses, by their first words.
func limitKey(msg string) string {
	const words = 3
	fields := strings.Fields(msg)
	return strings.Join(fields[:min(words, len(fields))], " ")
}
