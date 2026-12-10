// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSocketFunctionWire(t *testing.T) {
	const publicName = "network-connection-failures"
	output := &functionWireOutput{}
	input, commands := io.Pipe()
	defer commands.Close()
	defer input.Close()
	registry := collectorapi.Registry{}
	Register(registry, pidpublish.New())
	creator := registry["socket"]
	create := creator.CreateV2
	creator.CreateV2 = func() collectorapi.CollectorV2 {
		c := create().(*Collector)
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			var view *tcpoutcome.View
			return outcomeTestReader{
				read: func() (tcpoutcome.Counters, error) {
					now := time.Now()
					view = &tcpoutcome.View{
						From:           now.Add(-time.Millisecond),
						ScanStart:      now.Add(-375 * time.Microsecond),
						Through:        now,
						Expires:        now.Add(5 * time.Minute),
						OmittedDetails: 2,
						Rows: []tcpoutcome.Row{{
							CgroupID: 9007199254740993,
							NetNS:    98765,
							Address:  netip.MustParseAddr("::ffff:192.0.2.21"),
							Port:     8443,
							Outcome:  "refused",
							Count:    3,
							First:    now,
							Last:     now,
						}},
					}
					return tcpoutcome.Counters{Started: 5, Refused: 5, OmittedDetails: 2}, nil
				},
				close:  func() {},
				recent: func() (*tcpoutcome.View, error) { return view, nil },
			}, nil
		}
		return c
	}
	registry["socket"] = creator

	proc, err := composition.NewProcess(composition.Config{
		PluginName:      "ebpf-dev",
		Input:           input,
		Output:          output,
		Modules:         registry,
		Defaults:        confgroup.Registry{"socket": {UpdateEvery: 1}},
		AutoEnable:      true,
		ShutdownTimeout: time.Second,
		DiscoveryProviders: []discovery.ProviderFactory{
			discovery.NewProviderFactory("socket-fixture", func(discovery.BuildContext) (discovery.Discoverer, bool, error) {
				return functionWireSource{}, true, nil
			}),
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- proc.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = input.Close()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("socket Function process did not stop")
		}
	})

	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), `FUNCTION GLOBAL "network-connection-failures"`)
	}, 5*time.Second, 5*time.Millisecond, "publication missing: %s", output.String())
	var registration string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.HasPrefix(line, `FUNCTION GLOBAL "network-connection-failures"`) {
			registration = line
			break
		}
	}
	assert.Contains(t, registration, `"top" 0x0013 100 3`)
	assert.NotContains(t, output.String(), `FUNCTION GLOBAL "socket:network-connection-failures"`)

	schema := loadFunctionWireSchema(t)
	info := callSocketFunction(t, commands, output, "failure-info", publicName+" info", "0x0013", 200)
	require.NoError(t, schema.Validate(info))
	assert.Equal(t, false, info["has_history"])
	assert.Empty(t, info["accepted_params"])
	assert.Empty(t, info["required_params"])
	for _, key := range []string{"data", "columns", "tcp_failure_coverage", "retention_warning"} {
		assert.NotContains(t, info, key)
	}

	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), "SET 'refused' = 5")
	}, 5*time.Second, 5*time.Millisecond, "first sample missing: %s", output.String())
	for i, mask := range []string{"0x0", "0x1", "0x3", "0x11"} {
		denied := callSocketFunction(t, commands, output, fmt.Sprintf("denied-data-%d", i), publicName, mask, 403)
		assert.Equal(t, "Sensitive TCP failure access is required.", denied["errorMessage"])
		for _, key := range []string{"data", "columns", "tcp_failure_coverage", "retention_warning"} {
			assert.NotContains(t, denied, key)
		}
	}
	deniedInfo := callSocketFunction(t, commands, output, "denied-info", publicName+" info", "0x3", 403)
	assert.NotContains(t, deniedInfo, "help")
	data := callSocketFunction(t, commands, output, "failure-data", publicName, "0x0013", 200)
	require.NoError(t, schema.Validate(data))
	assert.Equal(t, false, data["has_history"])
	assert.Empty(t, data["required_params"])
	assert.Equal(t, "last_seen", data["default_sort_column"])
	assert.Equal(t, true, data["partial"])
	coverage := data["tcp_failure_coverage"].(map[string]any)
	assert.Equal(t, float64(2), coverage["omitted_details"])
	assert.Greater(t, coverage["through"].(float64), coverage["from"].(float64))
	assert.Equal(t, coverage["through"], coverage["scan_end"])
	assert.Equal(t, coverage["through"].(float64)-375, coverage["scan_start"])
	assert.Contains(t, data["retention_warning"], "one poll")
	rows := data["data"].([]any)
	require.Len(t, rows, 1)
	row := rows[0].([]any)
	require.Len(t, row, 11)
	assert.Equal(t, []any{"Unresolved", "9007199254740993", "98765", "IPv6", "::ffff:192.0.2.21", float64(8443), "refused", float64(3)}, row[:8])
	assert.Equal(t, row[8], row[9])
	assert.Contains(t, data["retention_warning"], "Omitted details 2.")

	shutdown, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, proc.Terminate(shutdown))
	assert.Contains(t, output.String(), `FUNCTION_DEL GLOBAL "network-connection-failures"`)
}

type functionWireSource struct{}

func (functionWireSource) Run(ctx context.Context, out chan<- []*confgroup.Group) {
	group := &confgroup.Group{
		Source: "socket-fixture",
		Configs: []confgroup.Config{{
			"module":               "socket",
			"name":                 "socket",
			"update_every":         1,
			"collect_tcp_outcomes": true,
			"__source_type__":      "user",
			"__source__":           "socket-fixture",
			"__provider__":         "socket-fixture",
		}},
	}
	select {
	case out <- []*confgroup.Group{group}:
	case <-ctx.Done():
		return
	}
	<-ctx.Done()
}

type functionWireOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (out *functionWireOutput) Write(p []byte) (int, error) {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.buf.Write(p)
}

func (out *functionWireOutput) String() string {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.buf.String()
}

func callSocketFunction(
	t *testing.T, input io.Writer, output *functionWireOutput, uid, command, mask string, status int,
) map[string]any {
	t.Helper()
	_, err := fmt.Fprintf(input, "FUNCTION %s 5 %q %s \"user=fixture\"\n", uid, command, mask)
	require.NoError(t, err)
	prefix := "FUNCTION_RESULT_BEGIN " + uid + " "
	var frame string
	require.Eventually(t, func() bool {
		_, after, ok := strings.Cut(output.String(), prefix)
		if !ok {
			return false
		}
		frame, _, ok = strings.Cut(after, "\nFUNCTION_RESULT_END")
		return ok
	}, 5*time.Second, 5*time.Millisecond, "Function result missing for %s", command)
	header, body, found := strings.Cut(frame, "\n")
	require.True(t, found)
	require.Contains(t, header, fmt.Sprintf("%d application/json", status), body)
	var response map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &response))
	return response
}

func loadFunctionWireSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	input, err := os.Open("../../../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	defer input.Close()
	raw, err := jsonschema.UnmarshalJSON(input)
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	const file = "FUNCTION_UI_SCHEMA.json"
	require.NoError(t, compiler.AddResource(file, raw))
	schema, err := compiler.Compile(file)
	require.NoError(t, err)
	return schema
}
