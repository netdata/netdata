// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunittest

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

type urlConfig struct {
	URL      string `yaml:"url"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type urlCollector struct{ urlConfig }

const testDefaultURL = "http://127.0.0.1:8080/status"

func newURLCollector() *urlCollector {
	return &urlCollector{urlConfig: urlConfig{URL: testDefaultURL}}
}

func (c *urlCollector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		URL string `yaml:"url"`
	}{URL: c.URL}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.URLTarget(cfg.URL, map[string]int{"redis": 6379})
}

type addressConfig struct {
	Options struct {
		Address string `yaml:"address"`
		Token   string `yaml:"token"`
	} `yaml:"options"`
}

type addressCollector struct{ addressConfig }

func (c *addressCollector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	var cfg struct {
		Options struct {
			Address string `yaml:"address"`
		} `yaml:"options"`
	}
	cfg.Options.Address = c.Options.Address
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.AddressTarget(cfg.Options.Address, 0)
}

func TestAssertURLTarget(t *testing.T) {
	for _, scheme := range []string{"http", "https", "redis"} {
		t.Run(scheme, func(t *testing.T) {
			defaults := map[string]int{"http": 80, "https": 443, "redis": 6379}
			AssertURLTarget(t, Endpoint{
				New:         func() Declare { return newURLCollector().TargetIdentity },
				Config:      urlConfig{},
				Key:         "url",
				Scheme:      scheme,
				DefaultPort: defaults[scheme],
				Default:     testDefaultURL,
				Credentials: []string{"username", "password"},
			})
		})
	}
}

func TestAssertAddressTarget(t *testing.T) {
	AssertAddressTarget(t, Endpoint{
		New:         func() Declare { return (&addressCollector{}).TargetIdentity },
		Config:      addressConfig{},
		Key:         "options.address",
		Credentials: []string{"options.token"},
	})
}
