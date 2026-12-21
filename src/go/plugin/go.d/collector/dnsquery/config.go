// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode       string           `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Domains     []string         `yaml:"domains" json:"domains"`
	Servers     []string         `yaml:"servers" json:"servers"`
	Network     string           `yaml:"network,omitempty" json:"network"`
	RecordType  string           `yaml:"record_type,omitempty" json:"record_type"`
	RecordTypes []string         `yaml:"record_types,omitempty" json:"record_types"`
	Port        int              `yaml:"port,omitempty" json:"port"`
}

func (c *Collector) verifyConfig() error {
	if len(c.Domains) == 0 {
		return errors.New("no domains specified")
	}

	switch c.Network {
	case "", "udp", "tcp", "tcp-tls":
	default:
		return fmt.Errorf("wrong network transport : %s", c.Network)
	}

	if c.RecordType != "" {
		c.Warning("'record_type' config option is deprecated, use 'record_types' instead")
		c.RecordTypes = append(c.RecordTypes, c.RecordType)
	}

	if len(c.RecordTypes) == 0 {
		return errors.New("no record types specified")
	}

	return nil
}
