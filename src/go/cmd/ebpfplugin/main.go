// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/netdata/netdata/go/plugins/cmd/internal/agenthost"
	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/cli"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/hostinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/disk"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/filesystem"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/irq"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/mdflush"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/mount"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/oomkill"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/shm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/swap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/sync"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/vfs"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func main() {
	executable.Name = "ebpf-dev"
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

	// The installer grants tracing and packet socket capabilities while preserving the caller's
	// filesystem identity for the framework's config, vnode and state paths.
	if os.Geteuid() != os.Getuid() || os.Getegid() != os.Getgid() {
		fmt.Fprintln(os.Stderr, "ebpf-dev.plugin requires matching real and effective IDs")
		os.Exit(1)
	}

	pluginconfig.MustInit(pluginconfig.InitInput{
		ConfDir:   opts.ConfDir,
		WatchPath: opts.WatchPath,
	})
	if level := pluginconfig.EnvLogLevel(); level != "" {
		logger.Level.SetByName(level)
	}
	if opts.Debug {
		logger.Level.Set(slog.LevelDebug)
	}

	registry := collectorapi.Registry{}
	publisher := pidpublish.New()
	classifiers := workload.New()
	cachestat.Register(registry, publisher)
	dcstat.Register(registry, publisher)
	disk.Register(registry)
	history := dns.NewHistory()
	dns.Register(registry, history)
	fd.Register(registry, publisher)
	filesystem.Register(registry)
	irq.Register(registry)
	mdflush.Register(registry)
	mount.Register(registry)
	oomkill.Register(registry, classifiers)
	process.Register(registry, classifiers)
	shm.Register(registry, classifiers)
	socket.Register(registry, publisher)
	swap.Register(registry, classifiers)
	sync.Register(registry)
	vfs.Register(registry, classifiers)

	a := agent.New(agent.Config{
		Name:                      executable.Name,
		ModuleRegistry:            registry,
		Services:                  []composition.ProcessService{publisher, history},
		ProcessFunctions:          []funcapi.ProcessFunctionProvider{dns.HistoryProvider(history)},
		PluginConfigDir:           pluginconfig.ConfigDir(),
		CollectorsConfigDir:       pluginconfig.CollectorsDir(),
		CollectorsConfigWatchPath: pluginconfig.CollectorsConfigWatchPaths(),
		VarLibDir:                 pluginconfig.VarLibDir(),
		IsInsideK8s:               hostinfo.IsInsideK8sCluster(),
		RunModePolicy:             policy.Agent(terminal.IsTerminal()),
		DiscoveryProviders: []discovery.ProviderFactory{
			discoveryproviders.File(),
			discoveryproviders.Dummy(),
		},
		DisableServiceDiscovery: true,
		RunModule:               opts.Module,
		RunJob:                  opts.Job,
		MinUpdateEvery:          opts.UpdateEvery,
	})
	result := agenthost.Run(a)
	if result.Err != nil {
		a.Errorf("plugin exiting after Agent failure: %v", result.Err)
		os.Exit(1)
	}
	if result.ExitRequired {
		os.Exit(0)
	}
}
