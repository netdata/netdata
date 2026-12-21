// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type Config struct {
	Vnode              string `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty" json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `yaml:",inline" json:""`
	Repositories       []string `yaml:"repositories" json:"repositories"`
}

// Mirror chartengine/identity.go. Repositories with the same chart ID would have their readings added together.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("url not set")
	}
	if len(c.Repositories) == 0 {
		return errors.New("repositories not set")
	}
	seen := make(map[string]string, len(c.Repositories))
	for _, name := range c.Repositories {
		if strings.TrimSpace(name) == "" {
			return errors.New("repository name is empty")
		}
		id := chartIDReplacer.Replace(name)
		if other, ok := seen[id]; ok {
			if other == name {
				return fmt.Errorf("duplicate repository %q", name)
			}
			return fmt.Errorf("repositories %q and %q produce the same chart ID, configure them in separate jobs", other, name)
		}
		seen[id] = name
	}
	return nil
}
