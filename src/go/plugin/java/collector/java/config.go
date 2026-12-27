// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

type Config struct {
	LiveInstrumentation bool   `yaml:"live_instrumentation" json:"live_instrumentation"`
	Include             string `yaml:"include" json:"include"`
}

func defaultConfig() *Config {
	return &Config{
		Include: "*",
	}
}

// selects reports whether the job may monitor this JVM.
func (c *Collector) selects(p jvm.Process) bool {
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
