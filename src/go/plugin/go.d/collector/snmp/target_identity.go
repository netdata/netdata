// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the device for high availability. A job that creates
// its own vnode identifies the node it creates, with the same GUID derivation
// as the device refresh; otherwise the device address and port. Credentials,
// profiles and protocol options are not part of the identity.
func (c *Collector) TargetIdentity() (ownershipunit.TargetIdentity, error) {
	address := strings.TrimSpace(c.Hostname)
	if address == "" {
		err := errors.New("SNMP hostname is required")
		return ownershipunit.TargetIdentity{}, dyncfg.NewPublicError(err.Error(), err)
	}
	if c.CreateVnode && c.Vnode == "" {
		guid := c.LocalVnode.GUID
		if guid == "" {
			guid = uuid.NewSHA1(uuid.NameSpaceDNS, []byte(c.Hostname)).String()
		}
		return ownershipunit.TargetIdentity{NodeGUID: guid}, nil
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"address": address,
		"port":    strconv.Itoa(c.Options.Port),
	}}, nil
}
