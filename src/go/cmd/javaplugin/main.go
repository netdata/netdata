// SPDX-License-Identifier: GPL-3.0-or-later

// java.plugin hosts one editable Java application monitoring job.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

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

const usage = `java.plugin monitors local Java applications for Netdata.

The Netdata Agent starts the plugin. Opt in through Dynamic Configuration or java/java.conf.

java.plugin [OPTION]
      --status    List recorded JVMs that may need a restart to unload monitoring
  -v, --version   Show the Netdata version
  -h, --help      Show this help`

func main() {
	executable.Name = "java"
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "-h", "--help":
			fmt.Println(usage)
			return
		case "-v", "--version":
			fmt.Printf("%s.plugin, version: %s\n", executable.Name, buildinfo.Version)
			return
		}
	}

	pluginconfig.MustInit(pluginconfig.InitInput{})
	dir := filepath.Join(pluginconfig.StateDir(), "java")
	if len(os.Args) == 2 && os.Args[1] == "--status" {
		pids, err := java.ResidualPIDs(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("Recorded live JVMs that may require restart to unload monitoring: %v\n", pids)
		return
	}
	if !daemonMode() {
		fmt.Fprintln(agentOutput{os.Stdout}, "DISABLE")
		return
	}
	a := agent.New(agent.Config{
		Name:                    executable.Name,
		PluginConfigDir:         pluginconfig.ConfigDir(),
		CollectorsConfigDir:     pluginconfig.CollectorsDir(),
		VarLibDir:               pluginconfig.VarLibDir(),
		ModuleRegistry:          collectorapi.Registry{"java": java.Creator(java.RuntimeConfig{StateDir: dir})},
		RunModePolicy:           policy.Agent(false),
		MinUpdateEvery:          1,
		DiscoveryProviders:      []discovery.ProviderFactory{discoveryproviders.File(), discoveryproviders.Dummy()},
		DisableServiceDiscovery: true,
		DisableVnodes:           true,
	})
	a.Out = safewriter.New(agentOutput{os.Stdout})
	replaced := make(chan struct{})
	go watchExecutable(a, replaced)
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

// Older parents cannot resolve saved choices before the file job starts.
func daemonMode() bool {
	configDir := os.Getenv("NETDATA_USER_CONFIG_DIR")
	if len(os.Args) != 2 || terminal.IsTerminal() || os.Getenv("NETDATA_DYNCFG_RESTORE") != "1" ||
		os.Getenv("NETDATA_HOST_PREFIX") != "" || configDir == "" || filepath.Clean(configDir) != buildinfo.UserConfigDir {
		return false
	}
	n, err := strconv.Atoi(os.Args[1])
	return err == nil && n > 0
}

// A running process can outlive removal or replacement of its executable.
// Stop all jobs, including any job started after a configuration reload.
func watchExecutable(a *agent.Agent, replaced chan<- struct{}) {
	path, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	image := path
	if runtime.GOOS == "linux" {
		image = "/proc/self/exe"
	}
	running, err := os.Stat(image)
	if err != nil {
		os.Exit(1)
	}
	for {
		installed, err := os.Stat(path)
		if err != nil || !os.SameFile(running, installed) {
			close(replaced)
			a.Info("java.plugin removed or replaced, stopping Java monitoring")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = a.Terminate(ctx)
			cancel()
			if err != nil {
				os.Exit(1)
			}
			return
		}
		time.Sleep(time.Second)
	}
}

// A wedged parent cannot be allowed to leave an injector running indefinitely.
// Exit releases the helper control pipe. The next owner recovers the journal.
type agentOutput struct{ dst io.Writer }

func (o agentOutput) Write(p []byte) (int, error) {
	deadline := time.AfterFunc(5*time.Second, func() { os.Exit(1) })
	defer deadline.Stop()
	return o.dst.Write(p)
}
