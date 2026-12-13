// SPDX-License-Identifier: GPL-3.0-or-later

// otelcol.plugin manages one bundled OpenTelemetry Collector per job.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/cmd/internal/agenthost"
	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/cli"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/hostinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/file"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/otelcol/collector/pipeline"
	"go.uber.org/automaxprocs/maxprocs"
)

func main() {
	executable.Name = "otelcol"
	_, _ = maxprocs.Set(maxprocs.Logger(func(string, ...any) {}))

	opts, err := cli.Parse(os.Args)
	if err != nil {
		if cli.IsHelp(err) {
			return
		}
		os.Exit(1)
	}
	if opts.Version {
		fmt.Printf("%s.plugin, version: %s\n", executable.Name, buildinfo.Version)
		return
	}
	pluginconfig.MustInit(pluginconfig.InitInput{ConfDir: opts.ConfDir, WatchPath: opts.WatchPath})
	if level := pluginconfig.EnvLogLevel(); level != "" {
		logger.Level.SetByName(level)
	}
	if opts.Debug {
		logger.Level.Set(slog.LevelDebug)
	}

	registry := collectorapi.Registry{}
	pipeline.Register(registry, filepath.Join(executable.Directory, "netdata-otelcol"), pluginconfig.CollectorsUserDirs())

	a := agent.New(agent.Config{
		Name:                      executable.Name,
		PluginConfigDir:           pluginconfig.ConfigDir(),
		CollectorsConfigDir:       pluginconfig.CollectorsDir(),
		CollectorsConfigWatchPath: pluginconfig.CollectorsConfigWatchPaths(),
		VarLibDir:                 pluginconfig.VarLibDir(),
		ModuleRegistry:            registry,
		IsInsideK8s:               hostinfo.IsInsideK8sCluster(),
		RunModePolicy:             policy.Agent(terminal.IsTerminal()),
		DiscoveryProviders:        []discovery.ProviderFactory{discovery.NewProviderFactory("file", jobFiles)},
		DisableServiceDiscovery:   true,
		RunModule:                 opts.Module,
		RunJob:                    opts.Job,
		MinUpdateEvery:            opts.UpdateEvery,
	})
	result := agenthost.Run(a)
	if result.Err != nil {
		a.Errorf("plugin exiting: %v", result.Err)
		os.Exit(1)
	}
	if result.ExitRequired {
		os.Exit(0)
	}
}

// jobFiles reads pipeline.conf like the standard file provider. Discovery needs
// at least one enabled provider, and other plugins add the dummy provider for a
// missing config file, which would start a default job. A pipeline job has no
// usable default, so an empty reader keeps the DynCfg template without a job.
func jobFiles(ctx discovery.BuildContext) (discovery.Discoverer, bool, error) {
	if len(ctx.ReadPaths)+len(ctx.Paths.CollectorsConfigWatchPath) == 0 {
		return file.NewReader(ctx.Registry, nil), true, nil
	}
	return discoveryproviders.File().Build(ctx)
}
