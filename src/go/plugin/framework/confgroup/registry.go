// SPDX-License-Identifier: GPL-3.0-or-later

package confgroup

import "github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"

type Registry map[string]Default

type Default struct {
	InputValidator     collectorapi.ConfigInputValidator `yaml:"-" json:"-"`
	MinUpdateEvery     int                               `yaml:"-"`
	UpdateEvery        int                               `yaml:"update_every"`
	AutoDetectionRetry int                               `yaml:"autodetection_retry"`
	Priority           int                               `yaml:"priority"`
	// HA is the module-level high availability option of a configuration
	// file, as decoded. It reaches the file's jobs that set no option and
	// reference no vnode; jobs created through DynCfg do not inherit it.
	HA any `yaml:"ha,omitempty"`
}

func (r Registry) Register(name string, def Default) {
	if name != "" {
		r[name] = def
	}
}

func (r Registry) Lookup(name string) (Default, bool) {
	def, ok := r[name]
	return def, ok
}
