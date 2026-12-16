// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Host               string           `yaml:"host"                          json:"host"`
	Ports              []int            `yaml:"ports"                         json:"ports"`
	UDPPorts           []int            `yaml:"udp_ports,omitempty"           json:"udp_ports"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

func (c *Collector) validateConfig() error {
	if c.Host == "" {
		return errors.New("missing required parameter: 'host' must be specified")
	}
	if len(c.Ports) == 0 && len(c.UDPPorts) == 0 {
		return errors.New("missing required parameters: at least one of 'ports' (TCP) or 'udp_ports' (UDP) must be specified")
	}
	return nil
}
