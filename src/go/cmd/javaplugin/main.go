// SPDX-License-Identifier: GPL-3.0-or-later

// java.plugin hosts the host-wide part of Java monitoring, the Java applications
// Function and one monitoring job per application.
package main

import (
	"fmt"
	"os"
	"os/user"
	"runtime/debug"
	"time"

	"github.com/netdata/netdata/go/plugins/cmd/internal/agenthost"
	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/safewriter"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/jvmsd"
	"go.uber.org/automaxprocs/maxprocs"
)

func init() {
	executable.Name = "java"
}

func main() {
	// The file capability makes Go run in secure mode, where a panic prints no
	// stack trace by default.
	debug.SetTraceback("single")
	_, _ = maxprocs.Set(maxprocs.Logger(func(string, ...any) {}))

	switch parseCommand(os.Args) {
	case commandHelp:
		fmt.Println(usage)
		return
	case commandVersion:
		fmt.Printf("%s.plugin, version: %s\n", executable.Name, buildinfo.Version)
		return
	case commandStatus:
		if err := printStatus(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	pluginconfig.MustInit(pluginconfig.InitInput{})

	if lvl := pluginconfig.EnvLogLevel(); lvl != "" {
		logger.Level.SetByName(lvl)
	}

	if terminal.IsTerminal() || !startedByCompatibleAgent(os.Args) {
		fmt.Fprintln(agentOutput{os.Stdout}, "DISABLE")
		return
	}

	// The host part outlives jobs and restarts of the job manager.
	apps := jvmsd.NewApplications(time.Now)
	javaHost := host.New(host.LocalSystem(), apps)
	a := agent.New(agent.Config{
		Name:                      executable.Name,
		PluginConfigDir:           pluginconfig.ConfigDir(),
		CollectorsConfigDir:       pluginconfig.CollectorsDir(),
		ServiceDiscoveryConfigDir: pluginconfig.ServiceDiscoveryDir(),
		VarLibDir:                 pluginconfig.VarLibDir(),
		ModuleRegistry: collectorapi.Registry{
			"java": java.Creator(javaHost),
		},
		ProcessFunctions: []funcapi.ProcessFunctionProvider{javafunc.Provider(javaHost)},
		Services:         []composition.ProcessService{javaHost},
		RunModePolicy:    policy.Agent(false),
		DiscoveryProviders: []discovery.ProviderFactory{
			discoveryproviders.File(),
			discoveryproviders.SD(jvmsd.Registry(apps, javaHost.Probe)),
		},
		MinUpdateEvery: 1,
		DisableVnodes:  true,
	})
	a.Out = safewriter.New(agentOutput{os.Stdout})

	a.Infof("plugin: name=%s, %s", a.Name, buildinfo.Info())
	if u, err := user.Current(); err == nil {
		a.Debugf("current user: name=%s, uid=%s", u.Username, u.Uid)
	}

	a.Infof("directories → config: %s | collectors: %s | varlib: %s",
		a.ConfigDir, a.CollectorsConfDir, a.VarLibDir)

	replaced := make(chan struct{})
	go stopWhenReplaced(a, replaced)

	result := agenthost.Run(a)
	if result.Err != nil {
		a.Errorf("plugin exiting after Agent failure: %v", result.Err)
		os.Exit(1)
	}
	if result.ExitRequired {
		os.Exit(0)
	}

	// Only after the host has joined all frame writers. A normal stop allows
	// respawn, but a partially replaced installation must wait for an Agent restart.
	select {
	case <-replaced:
		fmt.Fprintln(a.Out, "DISABLE")
	default:
	}
}
