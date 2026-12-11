// SPDX-License-Identifier: GPL-3.0-or-later

package mdflush

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

func resolveTarget(symbols io.Reader) (string, bool, error) {
	var makeRequest string
	scanner := bufio.NewScanner(symbols)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 && (len(fields) != 4 || fields[3] != "[md_mod]") {
			continue
		}
		if fields[1] != "t" && fields[1] != "T" {
			continue
		}
		symbol := fields[2]
		legacy := symbol == "md_make_request"
		if symbol != "md_submit_bio" && !legacy {
			continue
		}
		if len(fields) == 4 {
			symbol = "md_mod:" + symbol
		}
		if !legacy {
			return symbol, false, nil
		}
		makeRequest = symbol
	}
	if err := scanner.Err(); err != nil {
		return "", false, fmt.Errorf("mdflush: read kernel symbols: %w", err)
	}
	if makeRequest != "" {
		return makeRequest, true, nil
	}
	return "", false, errors.New("mdflush: neither md_submit_bio nor md_make_request is available in kernel text or md_mod")
}
