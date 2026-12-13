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

// fromURLKey declares through TargetFromURLKey, as most URL collectors do.
type fromURLKey struct{ urlConfig }

func (c *fromURLKey) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromURLKey(decode, c.URL, nil)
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
				Unit:        "target:go.d:example:a4c673b33123a8a6f74ec11c20ccb1f1",
			})
		})
	}
}

func TestAssertURLTargetFromURLKey(t *testing.T) {
	AssertURLTarget(t, Endpoint{
		New:         func() Declare { return (&fromURLKey{urlConfig{URL: "https://192.0.2.20/"}}).TargetIdentity },
		Config:      urlConfig{},
		Key:         "url",
		Scheme:      "https",
		DefaultPort: 443,
		Default:     "https://192.0.2.20/",
		Credentials: []string{"username", "password"},
		Unit:        "target:go.d:example:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

func TestAssertAddressTarget(t *testing.T) {
	AssertAddressTarget(t, Endpoint{
		New:         func() Declare { return (&addressCollector{}).TargetIdentity },
		Config:      addressConfig{},
		Key:         "options.address",
		Credentials: []string{"options.token"},
		Unit:        "target:go.d:example:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

type addressKeyConfig struct {
	Address  string `yaml:"address"`
	Password string `yaml:"password"`
}

// fromAddressKey declares through TargetFromAddressKey, as most address
// collectors do.
type fromAddressKey struct{ addressKeyConfig }

func (c *fromAddressKey) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromAddressKey(decode, c.Address, 11211)
}

func TestAssertAddressTargetFromAddressKey(t *testing.T) {
	AssertAddressTarget(t, Endpoint{
		New:         func() Declare { return (&fromAddressKey{addressKeyConfig{Address: "127.0.0.1:11211"}}).TargetIdentity },
		Config:      addressKeyConfig{},
		Key:         "address",
		DefaultPort: 11211,
		Default:     "127.0.0.1:11211",
		Credentials: []string{"password"},
		Unit:        "target:go.d:example:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}
