// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// cmdServerInfo asks for every value of serverInfo. Tor answers all of them, or none and an error.
const cmdServerInfo = "GETINFO traffic/read traffic/written uptime"

type serverInfo struct {
	bytesRead    int64
	bytesWritten int64
	uptime       int64 // seconds
}

// parseServerInfo takes the lines of the reply, such as "uptime=37".
func parseServerInfo(lines []string) (*serverInfo, error) {
	var info serverInfo
	missing := map[string]*int64{
		"traffic/read":    &info.bytesRead,
		"traffic/written": &info.bytesWritten,
		"uptime":          &info.uptime,
	}

	for _, line := range lines {
		key, s, _ := strings.Cut(line, "=")
		field, ok := missing[key]
		if !ok {
			return nil, fmt.Errorf("unexpected line: %s", line)
		}
		value, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("value of %s: %w", key, err)
		}
		*field = value
		delete(missing, key)
	}

	if len(missing) > 0 {
		keys := slices.Sorted(maps.Keys(missing))
		return nil, fmt.Errorf("no value for %s", strings.Join(keys, ", "))
	}
	return &info, nil
}
