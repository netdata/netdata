// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/cli"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/file"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// The test binary started with this variable is a plugin with one fixture collector. The value tells how it behaves.
const pluginEnv = "NETDATA_CALL_TEST_PLUGIN"

const (
	pluginStarts     = "starts"      // the job starts
	pluginStartsLate = "starts-late" // the first check of the job fails
	pluginFails      = "fails"       // every check of the job fails
)

const callTimeout = 30 * time.Second

func TestMain(m *testing.M) {
	if mode := os.Getenv(pluginEnv); mode != "" {
		if err := runPlugin(mode); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runPlugin is a plugin that parses its command line and runs an Agent as go.d.plugin does.
func runPlugin(mode string) error {
	opts, err := cli.Parse(os.Args)
	if err != nil {
		return err
	}
	// Jobs outside the stock directory belong to the user and stay after a failed check.
	pluginconfig.MustInit(pluginconfig.InitInput{
		ConfDir: opts.ConfDir,
	})
	a := agent.New(agent.Config{
		Name:                    "go.d",
		PluginConfigDir:         opts.ConfDir,
		CollectorsConfigDir:     opts.ConfDir,
		ModuleRegistry:          fixtureRegistry(mode),
		RunModule:               opts.Module,
		RunJob:                  opts.Job,
		MinUpdateEvery:          opts.UpdateEvery,
		RunModePolicy:           policy.Agent(terminal.IsTerminal()),
		DisableServiceDiscovery: true,
		DiscoveryProviders: []discovery.ProviderFactory{
			discovery.NewProviderFactory("file", func(ctx discovery.BuildContext) (discovery.Discoverer, bool, error) {
				d, err := file.NewDiscovery(file.Config{
					Registry: ctx.Registry,
					Read:     ctx.ReadPaths,
				})
				return d, err == nil, err
			}),
		},
	})
	return a.RunContext(context.Background())
}

func fixtureRegistry(mode string) collectorapi.Registry {
	checks := 0
	registry := collectorapi.Registry{}
	registry.Register("fixture", collectorapi.Creator{
		Create: func() collectorapi.CollectorV1 {
			return &collectorapi.MockCollectorV1{
				CheckFunc: func(context.Context) error {
					checks++
					if mode == pluginFails || mode == pluginStartsLate && checks == 1 {
						return errors.New("the fixture is not ready")
					}
					return nil
				},
			}
		},
		FunctionOnly: true,
		SharedFunctions: func() []funcapi.FunctionConfig {
			return []funcapi.FunctionConfig{{ID: "jobs", Name: "Jobs"}, {ID: "refused", Name: "Refused"}}
		},
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			return fixtureHandler{
				job: job.Name(),
			}
		},
	})
	return registry
}

type fixtureHandler struct{ job string }

func (fixtureHandler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (h fixtureHandler) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method == "refused" {
		return funcapi.ErrorResponse(403, "not enabled")
	}
	return &funcapi.FunctionResponse{
		Status:  200,
		Columns: map[string]any{"job": map[string]any{"index": 0}},
		Data:    [][]any{{h.job}},
	}
}

func (fixtureHandler) Cleanup(context.Context) {}

// pluginCommand returns the command of the fixture plugin, whose configuration has the jobs "local" and "other".
func pluginCommand(t *testing.T) []string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	conf := "jobs:\n  - name: other\n  - name: local\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.conf"), []byte(conf), 0o600))
	return []string{exe, "-c", dir}
}

func TestCallPlugin(t *testing.T) {
	type summary struct {
		Status       int     `json:"status"`
		ErrorMessage string  `json:"errorMessage"`
		Data         [][]any `json:"data"`
	}
	tests := map[string]struct {
		mode     string
		function string
		args     string
		want     summary
	}{
		"info": {
			mode:     pluginStarts,
			function: "fixture:jobs",
			args:     "info",
			want: summary{
				Status: 200,
			},
		},
		"data of the selected job": {
			mode:     pluginStarts,
			function: "fixture:jobs",
			args:     "__job:local",
			want: summary{
				Status: 200,
				Data:   [][]any{{"local"}},
			},
		},
		"an error status is a response": {
			mode:     pluginStarts,
			function: "fixture:refused",
			args:     "__job:local",
			want: summary{
				Status:       403,
				ErrorMessage: "not enabled",
			},
		},
		"a job that fails to start is restarted": {
			mode:     pluginStartsLate,
			function: "fixture:jobs",
			args:     "__job:local",
			want: summary{
				Status: 200,
				Data:   [][]any{{"local"}},
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(pluginEnv, test.mode)

			response, err := callPlugin(t.Context(), request{
				module:   "fixture",
				function: test.function,
				args:     test.args,
				job:      "local",
				timeout:  callTimeout,
				plugin:   pluginCommand(t),
			}, t.Output())

			require.NoError(t, err)
			var got summary
			require.NoError(t, json.Unmarshal(response, &got), "response: %s", response)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCallPlugin_Fails(t *testing.T) {
	tests := map[string]struct {
		mode    string
		plugin  []string // added to the command of the plugin
		timeout time.Duration
		check   func(t *testing.T, err error)
	}{
		"the plugin refuses its command line": {
			mode:    pluginStarts,
			plugin:  []string{"--no-such-flag"},
			timeout: callTimeout,
			check:   func(t *testing.T, err error) { assert.ErrorContains(t, err, "exit status 1") },
		},
		"the job never starts": {
			mode:    pluginFails,
			timeout: 2 * time.Second,
			check:   func(t *testing.T, err error) { assert.ErrorIs(t, err, context.DeadlineExceeded) },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(pluginEnv, test.mode)

			response, err := callPlugin(t.Context(), request{
				module:   "fixture",
				function: "fixture:jobs",
				job:      "local",
				timeout:  test.timeout,
				plugin:   append(pluginCommand(t), test.plugin...),
			}, t.Output())

			require.Error(t, err)
			assert.Empty(t, response)
			test.check(t, err)
		})
	}
}

func TestParseRequest(t *testing.T) {
	tests := map[string]struct {
		args    []string
		want    request
		wantErr string
	}{
		"defaults": {
			args: []string{"--function", "mysql:top-queries", "--", "go.d.plugin", "-c", "conf"},
			want: request{
				module:   "mysql",
				function: "mysql:top-queries",
				job:      "local",
				timeout:  90 * time.Second,
				plugin:   []string{"go.d.plugin", "-c", "conf"},
			},
		},
		"all options": {
			args: []string{
				"--function", "mysql:top-queries", "--args", "info", "--job", "db1", "--timeout", "5s", "go.d.plugin",
			},
			want: request{
				module:   "mysql",
				function: "mysql:top-queries",
				args:     "info",
				job:      "db1",
				timeout:  5 * time.Second,
				plugin:   []string{"go.d.plugin"},
			},
		},
		"no method": {
			args:    []string{"--function", "mysql", "go.d.plugin"},
			wantErr: "is not <module>:<method>",
		},
		"no plugin": {
			args:    []string{"--function", "mysql:top-queries"},
			wantErr: "the plugin command is missing",
		},
		"a double quote ends the command on the wire": {
			args:    []string{"--function", "mysql:top-queries", "--args", `a"b`, "go.d.plugin"},
			wantErr: "cannot carry double quotes",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseRequest(test.args, io.Discard)

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
