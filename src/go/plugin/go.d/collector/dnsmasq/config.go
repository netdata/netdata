// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string                     `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                        `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                        `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string                     `yaml:"address"                       json:"address"`
	Protocol           confopt.Enum[protocolSpec] `yaml:"protocol,omitempty"            json:"protocol"`
	Timeout            confopt.Duration           `yaml:"timeout,omitempty"             json:"timeout"`
}

// The DNS transports of the statistics queries, named as github.com/miekg/dns expects them.
const (
	protocolUDP    = "udp"
	protocolTCP    = "tcp"
	protocolTCPTLS = "tcp-tls"
)

type protocolSpec struct{}

func (protocolSpec) Values() []string { return []string{protocolUDP, protocolTCP, protocolTCPTLS} }
func (protocolSpec) Default() string  { return protocolUDP }

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("address is not set")
	}
	if err := c.Protocol.Validate(); err != nil {
		return fmt.Errorf("protocol: %w", err)
	}
	return nil
}
