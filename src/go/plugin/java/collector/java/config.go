// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// RuntimeConfig holds paths the plugin supplies. A job cannot change them.
type RuntimeConfig struct {
	StateDir string
	ProcDir  string
}

type Config struct {
	LiveInstrumentation bool   `yaml:"live_instrumentation" json:"live_instrumentation"`
	Include             string `yaml:"include" json:"include"`
}

func defaultConfig() *Config {
	return &Config{
		Include: "*",
	}
}

// validate returns the application selection of a valid configuration.
func (c *Collector) validate() (matcher.Matcher, error) {
	if !filepath.IsAbs(c.runtime.StateDir) || !filepath.IsAbs(c.runtime.ProcDir) {
		return nil, errors.New("absolute state and procfs paths are required")
	}
	return parseInclude(c.Include)
}

// selects reports whether the job may monitor this JVM.
func (c *Collector) selects(p protocol.Process) bool {
	return c.LiveInstrumentation && c.included.MatchString(p.Application)
}

// parseInclude refuses patterns that can never select an application.
func parseInclude(expr string) (matcher.Matcher, error) {
	patterns := strings.Fields(expr)
	if len(patterns) == 0 {
		return nil, errors.New("include must not be empty, use '*' to monitor every eligible application")
	}
	included, err := matcher.NewSimplePatternListMatcher(patterns)
	if err != nil {
		return nil, fmt.Errorf("invalid include pattern: %w", err)
	}
	return included, nil
}
