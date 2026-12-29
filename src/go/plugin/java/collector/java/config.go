// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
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

func (loadSpec) Values() []string {
	return []string{string(host.LoadNever), string(host.LoadStartup), string(host.LoadRuntime)}
}
func (loadSpec) Default() string { return string(host.LoadNever) }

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
	// A job with the name of a file or unit would run without finding a JVM. The hint
	// matters more than files such as orders.jar.jar, whose name does end in ".jar".
	// A version is no reason to refuse, because the name of orders-1-2.0.jar is orders-1.
	case strings.HasSuffix(c.Application, ".jar"):
		return errors.New(`application must be the JAR file name without ".jar" and version, ` +
			`such as "orders" for "orders-1.4.jar"`)
	case strings.HasSuffix(c.Service, ".service") || strings.Contains(c.Service, "@"):
		return errors.New(`service must be the name without ".service" and instance, ` +
			`such as "shop" for "shop@2.service"`)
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
