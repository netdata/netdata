// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"math"
	"path/filepath"
)

// RuntimeConfig holds paths the plugin supplies. A job cannot change them.
type RuntimeConfig struct {
	StateDir string
	ProcDir  string
}

type Config struct {
	LiveInstrumentation bool     `yaml:"live_instrumentation" json:"live_instrumentation"`
	ExcludeUIDs         []uint32 `yaml:"exclude_uids" json:"exclude_uids"`
}

func defaultConfig() *Config {
	return &Config{
		ExcludeUIDs: []uint32{},
	}
}

// validate returns the excluded UIDs of a valid configuration.
func (c *Collector) validate() (map[uint32]bool, error) {
	if !filepath.IsAbs(c.runtime.StateDir) || !filepath.IsAbs(c.runtime.ProcDir) {
		return nil, errors.New("absolute state and procfs paths are required")
	}
	return indexUIDs(c.ExcludeUIDs)
}

func (c *Collector) allows(uid uint32) bool {
	return c.LiveInstrumentation && !c.excludedUIDs[uid]
}

var errExcludeUIDs = errors.New("exclude_uids must be a list of unique decimal UIDs from 1 to 4294967294")

// indexUIDs refuses root, which is never monitored, and the UID that Linux
// reserves for "no user".
func indexUIDs(uids []uint32) (map[uint32]bool, error) {
	seen := make(map[uint32]bool, len(uids))
	for _, uid := range uids {
		if uid == 0 || uid == math.MaxUint32 || seen[uid] {
			return nil, errExcludeUIDs
		}
		seen[uid] = true
	}
	return seen, nil
}
