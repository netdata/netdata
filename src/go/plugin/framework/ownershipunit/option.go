// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
)

// OptionKey is the configuration key of the option on jobs, module defaults
// and vnode definitions.
const OptionKey = "ha"

// MaxNameLen is the longest manual unit name.
const MaxNameLen = 128

var nameRE = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Option is the high availability option as configured: whether a job, or
// every job of a vnode, is shared between the Agents of a group.
type Option struct {
	// Enabled, when set, decides whether the job is shared. When it is not
	// set, a manual name makes the job shared.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Name is the manual unit name: jobs with the same name move between
	// Agents together.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// Group is the group of the job; empty means the provider's only group.
	Group string `yaml:"group,omitempty" json:"group,omitempty"`
}

// Shared reports whether the option shares the job. An explicit
// "enabled: no" wins over a manual name.
func (o *Option) Shared() bool {
	if o == nil {
		return false
	}
	if o.Enabled != nil {
		return *o.Enabled
	}
	return o.Name != ""
}

// Copy returns an independent copy.
func (o *Option) Copy() *Option {
	if o == nil {
		return nil
	}
	c := *o
	if o.Enabled != nil {
		v := *o.Enabled
		c.Enabled = &v
	}
	return &c
}

// ParseOption reads the option from a decoded configuration value: the YAML
// or JSON mapping under OptionKey. A nil value means the option is not set
// and returns nil. The error messages quote no configured value except a
// reserved group name.
func ParseOption(raw any) (*Option, error) {
	if raw == nil {
		return nil, nil
	}
	var opt Option
	var anyKey bool
	set := func(key string, value any) error {
		anyKey = true
		switch key {
		case "enabled":
			v, ok := value.(bool)
			if !ok {
				return errors.New(OptionKey + ".enabled must be yes or no")
			}
			opt.Enabled = &v
		case "name":
			v, ok := value.(string)
			if !ok {
				return errors.New(OptionKey + ".name must be a string")
			}
			opt.Name = v
		case "group":
			v, ok := value.(string)
			if !ok {
				return errors.New(OptionKey + ".group must be a string")
			}
			opt.Group = v
		default:
			return fmt.Errorf("%s: unknown key %q (accepted: enabled, name, group)", OptionKey, key)
		}
		return nil
	}
	switch m := raw.(type) {
	case map[any]any:
		for k, v := range m {
			key, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("%s: keys must be strings", OptionKey)
			}
			if err := set(key, v); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k, v := range m {
			if err := set(k, v); err != nil {
				return nil, err
			}
		}
	default:
		return nil, errNotMapping
	}
	if !anyKey {
		return nil, errNothingSet
	}
	if err := opt.Validate(); err != nil {
		return nil, err
	}
	return &opt, nil
}

var (
	errNotMapping = fmt.Errorf("%s must be a mapping, for example '%s: {enabled: yes}' or '%s: {name: <unit name>}'",
		OptionKey, OptionKey, OptionKey)
	errNothingSet = fmt.Errorf("%s must set enabled or name", OptionKey)
)

// Validate checks the option's fields. A group alone does not say whether
// the job is shared, so enabled or name is required.
func (o *Option) Validate() error {
	if o == nil {
		return nil
	}
	if o.Enabled == nil && o.Name == "" {
		return errNothingSet
	}
	if o.Name != "" && (len(o.Name) > MaxNameLen || !nameRE.MatchString(o.Name)) {
		return fmt.Errorf("%s.name must be 1 to %d characters of lowercase letters, digits, '.', '_' and '-'",
			OptionKey, MaxNameLen)
	}
	if o.Group != "" {
		if err := ownership.ValidateGroupName(o.Group); err != nil {
			return fmt.Errorf("%s.group: %w", OptionKey, err)
		}
	}
	return nil
}

// UnmarshalYAML applies the grammar of ParseOption to typed configuration.
func (o *Option) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	return o.set(raw)
}

// UnmarshalJSON applies the grammar of ParseOption to typed configuration.
func (o *Option) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	return o.set(raw)
}

func (o *Option) set(raw any) error {
	if raw == nil {
		*o = Option{}
		return nil
	}
	parsed, err := ParseOption(raw)
	if err != nil {
		return err
	}
	*o = *parsed
	return nil
}
