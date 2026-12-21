// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

func (c *Collector) initExcludeMatchers() error {
	var err error
	if c.filesExclude, err = newExcludeMatcher(c.Files.Exclude); err != nil {
		return fmt.Errorf("files.exclude: %w", err)
	}
	if c.dirsExclude, err = newExcludeMatcher(c.Dirs.Exclude); err != nil {
		return fmt.Errorf("dirs.exclude: %w", err)
	}
	return nil
}

// newExcludeMatcher matches a path that any of the patterns matches.
func newExcludeMatcher(patterns []string) (matcher.Matcher, error) {
	exclude := matcher.FALSE()
	for _, pattern := range patterns {
		m, err := matcher.NewGlobMatcher(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern %q", pattern)
		}
		exclude = matcher.Or(exclude, m)
	}
	return exclude, nil
}
