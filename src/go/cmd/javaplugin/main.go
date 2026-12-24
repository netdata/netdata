// SPDX-License-Identifier: GPL-3.0-or-later

// javaplugin owns one fixed, locally authorized V2 job. The only inbound
// Function is a snapshot query. There are no mutable jobs or DynCfg routes.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/executable"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/safewriter"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

const usage = `java.plugin monitors local Java applications for Netdata.

The Netdata Agent starts the plugin. Enable monitoring locally in java-activation.conf.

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
		pids, err := collector.ResidualPIDs(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("Recorded live JVMs that may require restart to unload monitoring: %v\n", pids)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := run(ctx, dir); err != nil {
		if !errors.Is(err, collector.ErrDisabled) {
			fmt.Fprintln(os.Stderr, err)
		}
		fmt.Fprintln(agentOutput{os.Stdout}, "DISABLE")
	}
}

func run(parent context.Context, dir string) error {
	configDir := os.Getenv("NETDATA_USER_CONFIG_DIR")
	if len(os.Args) != 2 || os.Getenv("NETDATA_HOST_PREFIX") != "" || configDir == "" || filepath.Clean(configDir) != buildinfo.UserConfigDir {
		return collector.ErrDisabled
	}
	if n, err := strconv.Atoi(os.Args[1]); err != nil || n <= 0 {
		return collector.ErrDisabled
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	running, err := os.Stat("/proc/self/exe")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c := collector.New(collector.RuntimeConfig{StateDir: dir})
	out := safewriter.New(agentOutput{os.Stdout})
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "java", ModuleName: "java", Name: "java", FullName: "java",
		Module: c, Out: out, UpdateEvery: 1, StoreFirst: true, UseTickTime: true,
	})
	defer job.Cleanup()
	if err := job.AutoDetectionManaged(ctx); err != nil {
		return err
	}
	capsule, err := functions.NewInputCapsule(os.Stdin)
	if err != nil {
		return err
	}
	router := javafunc.Router{Source: c, Output: netdataapi.New(out)}
	managed := jobruntime.NewManagedRun(ctx, nil)
	done := make(chan struct{})
	go func() { defer close(done); job.StartManaged(managed) }()
	defer func() { managed.Stop(nil); <-done }()
	select {
	case <-ctx.Done():
		return nil
	case <-managed.StartupDone():
		if err := managed.StartupErr(); err != nil {
			return err
		}
	}
	router.Register()
	defer func() { cancel(); router.Output.FUNCTIONREMOVE(javafunc.Name) }()
	go func() {
		// EOF and QUIT both end the only process generation.
		_ = capsule.Run(ctx, router)
		cancel()
	}()
	// Keep the deadline on the wall clock so a clock step is visible.
	due := time.Now().Round(0).Add(time.Second)
	timer := time.NewTimer(time.Until(due))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-managed.Failed():
			return managed.Failure()
		case <-timer.C:
			now := time.Now()
			tick, next := intervalTick(due, now)
			due = next
			timer.Reset(due.Sub(now))
			if tick.IsZero() {
				continue
			}
			// A running process can outlive removal or replacement of its executable.
			installed, err := os.Stat(path)
			if err != nil || !os.SameFile(running, installed) {
				return errors.New("java.plugin removed or replaced, stopping Java monitoring")
			}
			job.TickAt(int(tick.Unix()), tick)
		}
	}
}

// Anchor each slot to its deadline. Rounding independent wake times can
// put two completed intervals in one Agent slot. Skip whole missed periods.
func intervalTick(due, now time.Time) (tick, next time.Time) {
	if now.Before(due) {
		// Recheck an early wake, or rebase after a backward clock step.
		if due.Sub(now) > time.Second {
			due = now.Round(0).Add(time.Second)
		}
		return time.Time{}, due
	}
	due = due.Add(now.Sub(due).Truncate(time.Second))
	return due.Truncate(time.Second), due.Add(time.Second)
}

// A wedged parent cannot be allowed to leave an injector running indefinitely.
// Exit releases the helper control pipe. The next owner recovers the journal.
type agentOutput struct{ dst io.Writer }

func (o agentOutput) Write(p []byte) (int, error) {
	deadline := time.AfterFunc(5*time.Second, func() { os.Exit(1) })
	defer deadline.Stop()
	return o.dst.Write(p)
}
