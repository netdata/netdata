// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Compiler clones may replace this static function. Cold fragments and similarly
// named symbols cover different code and cannot stand in for the whole function.
var lookupFastClone = regexp.MustCompile(`^lookup_fast(\.(isra|constprop|llvm)\.[0-9]+)+$`)

func resolveTargets(symbols io.Reader) (string, error) {
	var lookupFast, clone string
	var dLookup bool
	scanner := bufio.NewScanner(symbols)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// Module symbols have a fourth field. Both probes require kernel text.
		if len(fields) != 3 {
			continue
		}
		switch fields[1] {
		case "T", "t", "W", "w":
		default:
			continue
		}

		symbol := fields[2]
		switch symbol {
		case "lookup_fast":
			lookupFast = symbol
		case "d_lookup":
			dLookup = true
		default:
			if lookupFast == "" && clone == "" && strings.HasPrefix(symbol, "lookup_fast.") &&
				lookupFastClone.MatchString(symbol) {
				clone = symbol
			}
		}

		if lookupFast != "" && dLookup {
			return lookupFast, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("dcstat: read kernel symbols: %w", err)
	}

	if lookupFast == "" {
		lookupFast = clone
	}
	if lookupFast == "" {
		return "", fmt.Errorf("dcstat: no lookup_fast kernel text symbol found")
	}
	if !dLookup {
		return "", fmt.Errorf("dcstat: no d_lookup kernel text symbol found")
	}
	return lookupFast, nil
}
