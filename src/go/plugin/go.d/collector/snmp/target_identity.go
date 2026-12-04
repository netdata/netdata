// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// targetIdentityConfig holds the configuration fields that identify the
// device, decoded as written. The port is a string so that a reference
// decodes too; create_vnode is kept as decoded so that a reference does not
// fail the job; vnode is a name or a legacy inline object, as Config accepts.
type targetIdentityConfig struct {
	Hostname    string `yaml:"hostname"`
	CreateVnode any    `yaml:"create_vnode"`
	Vnode       any    `yaml:"vnode"`
	LocalVnode  struct {
		GUID string `yaml:"guid"`
	} `yaml:"local_vnode"`
	Options struct {
		Port string `yaml:"port"`
	} `yaml:"options"`
}

// TargetIdentity names the device for high availability. A job that creates
// its own vnode identifies the node it creates, with the same GUID derivation
// as the device refresh, when that node is known from the configuration as
// written; otherwise, and for a job that does not create a vnode, the device
// address and port. Credentials, profiles and protocol options are not part
// of the identity.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := targetIdentityConfig{Hostname: c.Hostname, CreateVnode: c.CreateVnode, Vnode: c.Vnode}
	cfg.LocalVnode.GUID = c.LocalVnode.GUID
	cfg.Options.Port = strconv.Itoa(c.Options.Port)
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}

	address := strings.TrimSpace(cfg.Hostname)
	if address == "" {
		err := errors.New("SNMP hostname is required")
		return ownershipunit.TargetIdentity{}, dyncfg.NewPublicError(err.Error(), err)
	}
	vnode, _ := cfg.Vnode.(string)
	if legacy, ok := inlineVnode(cfg.Vnode); ok {
		// A legacy inline vnode object is the node the job creates.
		vnode, cfg.LocalVnode.GUID = "", ""
		if guid, ok := legacy["guid"]; ok {
			cfg.LocalVnode.GUID = fmt.Sprint(guid)
		}
	}
	if createsVnode, _ := cfg.CreateVnode.(bool); createsVnode && vnode == "" {
		guid := cfg.LocalVnode.GUID
		if guid == "" {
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

func inlineVnode(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[any]any:
		object := make(map[string]any, len(m))
		for key, value := range m {
			object[fmt.Sprint(key)] = value
		}
		return object, true
	case map[string]any:
		return m, true
	}
	return nil, false
}
