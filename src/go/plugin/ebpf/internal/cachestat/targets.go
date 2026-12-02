// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// Target preferences follow the shipped Go cachestat resolver at
// 3eff8fb9b385d90a924d5541081be8c9dd7775a3.
type probe struct {
	symbol  string
	program string
}

func resolveTargets(symbols io.Reader) ([4]probe, error) {
	candidates := [4][]probe{
		{
			{symbol: "filemap_add_folio", program: "netdata_add_to_page_cache_lru_kprobe"},
			{symbol: "add_to_page_cache_lru", program: "netdata_add_to_page_cache_lru_kprobe"},
		},
		{
			{symbol: "folio_mark_accessed", program: "netdata_mark_page_accessed_kprobe"},
			{symbol: "mark_page_accessed", program: "netdata_mark_page_accessed_kprobe"},
		},
		{
			{symbol: "account_page_dirtied", program: "netdata_account_page_dirtied_kprobe"},
			{symbol: "__set_page_dirty", program: "netdata_set_page_dirty_kprobe"},
			{symbol: "__folio_mark_dirty", program: "netdata_folio_mark_dirty_kprobe"},
		},
		{
			{symbol: "mark_buffer_dirty", program: "netdata_mark_buffer_dirty_kprobe"},
		},
	}

	found := make(map[string]bool)
	for _, group := range candidates {
		for _, candidate := range group {
			found[candidate.symbol] = false
		}
	}

	scanner := bufio.NewScanner(symbols)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// Target names must come from built-in kernel text. Module symbols
		// carry a fourth field and cannot satisfy these probe targets.
		if len(fields) != 3 {
			continue
		}
		switch fields[1] {
		case "T", "t", "W", "w":
			if _, wanted := found[fields[2]]; wanted {
				found[fields[2]] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return [4]probe{}, fmt.Errorf("read kernel symbols: %w", err)
	}

	var targets [4]probe
	for i, group := range candidates {
		for _, candidate := range group {
			if found[candidate.symbol] {
				targets[i] = candidate
				break
			}
		}
		if targets[i].symbol == "" {
			names := make([]string, 0, len(group))
			for _, candidate := range group {
				names = append(names, candidate.symbol)
			}
			return [4]probe{}, fmt.Errorf("no cachestat kernel text symbol found among %s", strings.Join(names, ", "))
		}
	}
	return targets, nil
}

func selectDirectPrograms(targets *[4]probe, collectPIDs bool) bool {
	// Only these dirty hooks count every entry. The released __set_page_dirty
	// probe must also check page->mapping.
	switch targets[2].symbol {
	case "account_page_dirtied", "__folio_mark_dirty":
	default:
		return false
	}
	prefix := "cstat_"
	if collectPIDs {
		prefix = "cstat_map_"
	}
	for i, name := range [...]string{"add", "access", "dirtied", "buffer"} {
		targets[i].program = prefix + name
	}
	return true
}
