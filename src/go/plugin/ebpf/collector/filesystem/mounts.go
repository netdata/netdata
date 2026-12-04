// SPDX-License-Identifier: GPL-3.0-or-later

package filesystem

import (
	"bufio"
	"errors"
	"io"
	"os"
	"strings"
)

func mountedTypes(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	types := make(map[string]bool)
	r := bufio.NewReader(f)
	for {
		// Overlay mount options can exceed a Scanner's default line limit.
		line, err := r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(line) > 0 {
			_, fields, ok := strings.Cut(line, " - ")
			name, _, hasSource := strings.Cut(fields, " ")
			if !ok || !hasSource || name == "" {
				return nil, errors.New("malformed mountinfo entry")
			}
			if name == "nfs4" || knownFilesystem(name) {
				types[name] = true
			}
		}
		if errors.Is(err, io.EOF) {
			return types, nil
		}
	}
}
