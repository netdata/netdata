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

// targetIdentityConfig holds the configuration fields that identify the
// device, decoded as written. The port is a string so that a reference
// decodes too; create_vnode is kept as decoded so that a reference does not
// fail the job. A legacy inline vnode object is read as local_vnode, as
// Config reads it.
type targetIdentityConfig struct {
	Hostname    string `yaml:"hostname"`
	CreateVnode any    `yaml:"create_vnode"`
	Vnode       string `yaml:"vnode"`
	LocalVnode  struct {
		GUID string `yaml:"guid"`
	} `yaml:"local_vnode"`
	Options struct {
		Port string `yaml:"port"`
	} `yaml:"options"`
}

type plainTargetIdentityConfig targetIdentityConfig

func (c *targetIdentityConfig) UnmarshalYAML(unmarshal func(any) error) error {
	return unmarshalLegacyVnode(unmarshal, (*plainTargetIdentityConfig)(c))
}

// TargetIdentity names the device for high availability. A job that creates
// its own vnode identifies the node it creates, with the same GUID derivation
// as the device refresh, when that node is known from the configuration as
// written (a UUID, or a hostname that is an address or a host name);
// otherwise, and for a job that does not create a vnode, the device address
// and port. Credentials, profiles and protocol options are not part
// of the identity.
//
// A job whose device vnode would have no stale period is rejected: shared,
// it would stay online on a member that stopped collecting it.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := targetIdentityConfig{
		Hostname:    c.Hostname,
		CreateVnode: c.CreateVnode,
		Vnode:       c.Vnode,
	}
	cfg.LocalVnode.GUID = c.LocalVnode.GUID
	cfg.Options.Port = strconv.Itoa(c.Options.Port)
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}

	createVnode, _ := cfg.CreateVnode.(bool)
	createsVnode := createsDeviceVnode(createVnode, cfg.Vnode)
	// The threshold decodes into an int as the collector's own option does, so
	// 0.5 is 0. A value that does not, such as a reference, is known only once
	// resolved and is not checked here.
	threshold := struct {
		Value int `yaml:"vnode_device_down_threshold"`
	}{
		Value: c.VnodeDeviceDownThreshold,
	}
	thresholdKnown := decode(&threshold) == nil
	if createsVnode && thresholdKnown && !marksDeviceDown(threshold.Value) {
		return ownershipunit.TargetIdentity{}, ownershipunit.RejectConfig(
			"vnode_device_down_threshold must be at least 1 when ha is enabled: " +
				"the device vnode needs a stale period to go offline on a member that stops collecting it",
		)
	}

	address := strings.TrimSpace(cfg.Hostname)
	if address == "" {
		err := errors.New("SNMP hostname is required")
		return ownershipunit.TargetIdentity{}, dyncfg.NewPublicError(err.Error(), err)
	}
	if createsVnode {
		guid := cfg.LocalVnode.GUID
		// A hostname that is not an address or a host name as written, such
		// as a secret reference, names the node only once resolved, after
		// the job starts: no GUID is derived from it.
		if guid == "" && ownershipunit.LiteralHost(address) {
			guid = uuid.NewSHA1(uuid.NameSpaceDNS, []byte(cfg.Hostname)).String()
		}
		// A GUID that is not a UUID as written, such as a secret reference,
		// names the node only once resolved, after the job starts.
		if _, err := uuid.Parse(guid); err == nil {
			return ownershipunit.TargetIdentity{NodeGUID: guid}, nil
		}
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{
		"address": address,
		"port":    strings.TrimSpace(cfg.Options.Port),
	}}, nil
}
