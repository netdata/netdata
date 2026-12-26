// SPDX-License-Identifier: GPL-3.0-or-later

// java.plugin hosts one editable Java application monitoring job.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/cmd/internal/agenthost"
	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/safewriter"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java"
)

func main() {
	executable.Name = "java"

	cmd := parseCommand(os.Args)
	switch cmd {
	case commandHelp:
		fmt.Println(usage)
		return
	case commandVersion:
		fmt.Printf("%s.plugin, version: %s\n", executable.Name, buildinfo.Version)
		return
	}

	pluginconfig.MustInit(pluginconfig.InitInput{})

	stateDir := filepath.Join(pluginconfig.StateDir(), "java")
	if cmd == commandStatus {
		if err := printStatus(stateDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if terminal.IsTerminal() || !startedByCompatibleAgent(os.Args) {
		fmt.Fprintln(agentOutput{os.Stdout}, "DISABLE")
		return
	}

	a := agent.New(agent.Config{
		Name:                executable.Name,
		PluginConfigDir:     pluginconfig.ConfigDir(),
		CollectorsConfigDir: pluginconfig.CollectorsDir(),
		VarLibDir:           pluginconfig.VarLibDir(),
		ModuleRegistry:      collectorapi.Registry{"java": java.Creator(java.RuntimeConfig{StateDir: stateDir})},
		RunModePolicy:       policy.Agent(false),
		DiscoveryProviders: []discovery.ProviderFactory{
			discoveryproviders.File(),
			discoveryproviders.Dummy(),
		},
		MinUpdateEvery:          1,
		DisableServiceDiscovery: true,
		DisableVnodes:           true,
	})
	a.Out = safewriter.New(agentOutput{os.Stdout})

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
