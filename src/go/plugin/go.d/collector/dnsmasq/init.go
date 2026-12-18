// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"errors"
	"fmt"
	"slices"
)

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("'address' parameter not set")
	}
	if !isProtocolValid(c.Protocol) {
		return fmt.Errorf("'protocol' (%s) is not valid, expected one of %v", c.Protocol, validProtocols)
	}
	return nil
}

func isProtocolValid(protocol string) bool {
	return slices.Contains(validProtocols, protocol)
}

var validProtocols = []string{
	"udp",
	"tcp",
	"tcp-tls",
}
