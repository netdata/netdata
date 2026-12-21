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

// chartIDReplacer mirrors the label value sanitizer of the chart engine (chartengine/identity.go). Repositories with
// the same chart ID would have their readings added together.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("url not set")
	}
	return validateRepositories(c.Repositories)
}

func validateRepositories(names []string) error {
	if len(names) == 0 {
		return errors.New("repositories not set")
	}
	byChartID := make(map[string]string, len(names))
	for _, name := range names {
		if err := validateRepositoryName(name); err != nil {
			return err
		}
		id := chartIDReplacer.Replace(name)
		if other, ok := byChartID[id]; ok {
			if other == name {
				return fmt.Errorf("duplicate repository %q", name)
			}
			return fmt.Errorf("repositories %q and %q produce the same chart ID, configure them in separate jobs", other, name)
		}
		byChartID[id] = name
	}
	return nil
}

// validateRepositoryName requires the namespace/name form. Docker Hub answers a name without a namespace with the
// repository list of a namespace, and a name with a registry prefix (docker.io/...) with a 404 that gives no reason.
func validateRepositoryName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("repository name is empty")
	}
	namespace, repo, ok := strings.Cut(name, "/")
	if !ok || namespace == "" || repo == "" || strings.Contains(repo, "/") {
		return fmt.Errorf("repository %q is not in the namespace/name form (official images are in the library namespace, such as library/nginx)", name)
	}
	return nil
}
