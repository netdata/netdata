// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Rack               int              `yaml:"rack"                          json:"rack"`
	Slot               int              `yaml:"slot"                          json:"slot"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	RequestDelay       confopt.Duration `yaml:"request_delay"                 json:"request_delay"`
	Tags               []TagConfig      `yaml:"tags"                          json:"tags"`
}

type TagConfig struct {
	plctag.Config `yaml:",inline" json:""`

	Address string `yaml:"address"        json:"address"`
	Type    string `yaml:"type,omitempty" json:"type"`
}

const defaultPort = "102"

func defaultConfig() Config {
	return Config{
		Address:      "127.0.0.1:" + defaultPort,
		Slot:         1,
		Timeout:      confopt.Duration(2 * time.Second),
		RequestDelay: confopt.Duration(20 * time.Millisecond),
	}
}

// parse returns the address and the type name, which follows from the address when it is not set.
func (t TagConfig) parse() (address, string, error) {
	a, err := parseAddress(t.Address)
	if err != nil {
		return a, "", fmt.Errorf("invalid 'address' %q: %w", t.Address, err)
	}
	name := strings.ToLower(t.Type)
	if name == "" {
		name = a.defaultType()
	}
	return a, name, a.checkType(name)
}

func (c *Config) validate() error {
	var errs []error

	if c.Address == "" {
		errs = append(errs, errors.New("'address' is not set"))
	}
	if c.Rack < 0 || c.Rack > 7 {
		errs = append(errs, errors.New("'rack' must be between 0 and 7"))
	}
	if c.Slot < 0 || c.Slot > 31 {
		errs = append(errs, errors.New("'slot' must be between 0 and 31"))
	}
	if c.Timeout.Duration() <= 0 {
		errs = append(errs, errors.New("'timeout' must be positive"))
	}
	if c.RequestDelay.Duration() < 0 {
		errs = append(errs, errors.New("'request_delay' cannot be negative"))
	}

	common := make([]plctag.Config, 0, len(c.Tags))
	for i, tag := range c.Tags {
		common = append(common, tag.Config)
		if _, _, err := tag.parse(); err != nil {
			errs = append(errs, fmt.Errorf("tags[%d] (%q): %w", i+1, tag.Name, err))
		}
	}
	errs = append(errs, plctag.Validate(common))

	return errors.Join(errs...)
}
