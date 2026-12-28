// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"errors"
	"fmt"

	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

type Config struct {
	// The job manager sets the name and the interval. They are no options of the form.
	Name        string `yaml:"name,omitempty"         json:"-"`
	UpdateEvery int    `yaml:"update_every,omitempty" json:"-"`

	Application string                 `yaml:"application"       json:"application"`
	Service     string                 `yaml:"service,omitempty" json:"service,omitempty"`
	Account     string                 `yaml:"account,omitempty" json:"account,omitempty"`
	Load        confopt.Enum[loadSpec] `yaml:"load,omitempty"    json:"load"`
}

type loadSpec struct{}

func (loadSpec) Values() []string { return []string{string(host.LoadNever), string(host.LoadRuntime)} }
func (loadSpec) Default() string  { return string(host.LoadNever) }

func defaultConfig() Config {
	var load loadSpec
	return Config{
		Load: confopt.Enum[loadSpec](load.Default()),
	}
}

func (c Config) target() jvm.Application {
	return jvm.Application{
		Name:    c.Application,
		Service: c.Service,
		Account: c.Account,
	}
}

func (c Config) validate() error {
	switch {
	case c.Application == "":
		return errors.New("application is required")
	case c.Service == "" && c.Account == "":
		return errors.New("service is required, or account for an application outside a systemd service")
	case c.Service != "" && c.Account != "":
		return errors.New("set either service or account, not both")
	case c.UpdateEvery != 0 && c.UpdateEvery != 1:
		return fmt.Errorf(
			"update_every must be 1, because applications send metrics every second, got %d",
			c.UpdateEvery,
		)
	}
	if err := c.Load.Validate(); err != nil {
		return fmt.Errorf("load %w", err)
	}
	// Saved settings belong to the name. One name per application also means one
	// job per application.
	if name := c.target().JobName(); c.Name != name {
		return fmt.Errorf("the name of the job for this application must be %q, got %q", name, c.Name)
	}
	return nil
}

// preview is a configuration that the job manager only converts to YAML. It refuses
// what a job would refuse. The name can be missing, because it is also a parameter
// of the request.
type preview struct {
	Config `yaml:",inline"`
}

func (p *preview) UnmarshalYAML(unmarshal func(any) error) error {
	if err := unmarshal(&p.Config); err != nil {
		return err
	}
	c := p.Config
	if c.Name == "" {
		c.Name = c.target().JobName()
	}
	return c.validate()
}

// UnmarshalJSON decodes in two steps, as the job manager does for a job.
func (p *preview) UnmarshalJSON(data []byte) error {
	var options confgroup.Config
	if err := json.Unmarshal(data, &options); err != nil {
		return err
	}
	data, err := yaml.Marshal(options)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, p)
}
