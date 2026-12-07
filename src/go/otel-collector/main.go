// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin

package main

import (
	"fmt"
	"os"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/confmap/provider/envprovider"
	"go.opentelemetry.io/collector/confmap/provider/fileprovider"
	"go.opentelemetry.io/collector/otelcol"
)

// Keep this version in sync with the Collector and Contrib modules in go.mod.
const collectorVersion = "0.157.0"

func main() {
	settings := otelcol.CollectorSettings{
		BuildInfo: component.BuildInfo{
			Command:     "netdata-otelcol",
			Description: "OpenTelemetry Collector for Netdata",
			Version:     collectorVersion,
		},
		Factories: collectorFactories,
		ConfigProviderSettings: otelcol.ConfigProviderSettings{
			ResolverSettings: confmap.ResolverSettings{
				DefaultScheme: "env",
				ProviderFactories: []confmap.ProviderFactory{
					envprovider.NewFactory(),
					fileprovider.NewFactory(),
				},
			},
		},
		ProviderModules: map[string]string{
			"env":  "go.opentelemetry.io/collector/confmap/provider/envprovider",
			"file": "go.opentelemetry.io/collector/confmap/provider/fileprovider",
		},
	}

	if len(os.Args) > 1 && (os.Args[1] == "managed" || os.Args[1] == "managed-validate") {
		if err := runManaged(settings, os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := otelcol.NewCommand(settings).Execute(); err != nil {
		os.Exit(1)
	}
}
