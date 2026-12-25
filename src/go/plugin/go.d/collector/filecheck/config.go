// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type (
	Config struct {
		UpdateEvery    int              `yaml:"update_every,omitempty"    json:"update_every"`
		DiscoveryEvery confopt.Duration `yaml:"discovery_every,omitempty" json:"discovery_every"`
		Files          filesConfig      `yaml:"files"                     json:"files"`
		Dirs           dirsConfig       `yaml:"dirs"                      json:"dirs"`
	}
	filesConfig struct {
		Include []string `yaml:"include"           json:"include"`
		Exclude []string `yaml:"exclude,omitempty" json:"exclude"`
	}
	dirsConfig struct {
		Include        []string `yaml:"include"           json:"include"`
		Exclude        []string `yaml:"exclude,omitempty" json:"exclude"`
		CollectDirSize bool     `yaml:"collect_dir_size"  json:"collect_dir_size"`
	}
)

func (c *Collector) validateConfig() error {
	if len(c.Files.Include) == 0 && len(c.Dirs.Include) == 0 {
		return errors.New("files.include and dirs.include are both empty")
	}
	return nil
}
