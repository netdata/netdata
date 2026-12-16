// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

// headerRule is a parsed header_match entry.
type headerRule struct {
	key     string
	value   matcher.Matcher // nil accepts any value
	exclude bool
}

// parseHeaderRules skips entries without a key.
func parseHeaderRules(configs []headerMatchConfig) ([]headerRule, error) {
	var rules []headerRule
	for _, cfg := range configs {
		if cfg.Key == "" {
			continue
		}

		rule := headerRule{
			key:     cfg.Key,
			exclude: cfg.Exclude,
		}
		if cfg.Value != "" {
			m, err := matcher.Parse(cfg.Value)
			if err != nil {
				return nil, fmt.Errorf("header '%s', value '%s': %w", cfg.Key, cfg.Value, err)
			}
			rule.value = m
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// satisfiedBy treats a header with an empty value as absent.
func (r headerRule) satisfiedBy(header http.Header) bool {
	value := header.Get(r.key)
	found := value != "" && (r.value == nil || r.value.MatchString(value))
	return found != r.exclude
}
