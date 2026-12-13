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
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSocketFunctionWire(t *testing.T) {
	const publicName = "network-connection-failures"
	const retransmissionsName = "network-tcp-retransmissions"
	output := &functionWireOutput{}
	input, commands := io.Pipe()
	defer commands.Close()
	defer input.Close()
	registry := collectorapi.Registry{}
	Register(registry, pidpublish.New())
	creator := registry["socket"]
	create := creator.CreateV2
	var retransmissionAttaches, acceptOverflowAttaches atomic.Int32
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
		c.openRetransmissions = func() (tcpretransmit.Reader, error) {
			retransmissionAttaches.Add(1)
			return &wireRetransmissionReader{retransmissionTestReader{
				groups:       []tcpretransmit.Group{testRetransmissionGroup(5)},
				unattributed: 3,
				counts:       tcpretransmit.Counters{Untracked: 2},
			}}, nil
		}
		c.openAcceptOverflows = func() (tcpaccept.Reader, error) {
			acceptOverflowAttaches.Add(1)
			return &wireAcceptOverflowReader{acceptOverflowTestReader{
				groups:       []tcpaccept.Group{testAcceptOverflowGroup(13)},
				unattributed: 7,
				counts:       tcpaccept.Counters{Errors: 2},
			}}, nil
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

	for _, method := range []string{publicName, retransmissionsName, acceptOverflowMethod} {
		prefix := fmt.Sprintf("FUNCTION GLOBAL %q", method)
		require.Eventually(t, func() bool {
			return strings.Contains(output.String(), prefix)
		}, 5*time.Second, 5*time.Millisecond, "publication missing: %s", output.String())
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.HasPrefix(line, prefix) {
				assert.Contains(t, line, `"top" 0x0013 100 3`)
				break
			}
		}
		assert.NotContains(t, output.String(), fmt.Sprintf("FUNCTION GLOBAL %q", "socket:"+method))
	}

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

	info = callSocketFunction(t, commands, output, "retransmission-info", retransmissionsName+" info", "0x0013", 200)
	require.NoError(t, schema.Validate(info))
	assert.Equal(t, false, info["has_history"])
	assert.Empty(t, info["accepted_params"])
	assert.Empty(t, info["required_params"])
	for _, key := range []string{"data", "columns", "tcp_retransmission_coverage", "retention_warning"} {
		assert.NotContains(t, info, key)
	}
	for i, mask := range []string{"0x0", "0x1", "0x3", "0x11"} {
		denied := callSocketFunction(t, commands, output, fmt.Sprintf("retransmission-denied-%d", i), retransmissionsName, mask, 403)
		for _, key := range []string{"data", "columns", "tcp_retransmission_coverage", "retention_warning"} {
			assert.NotContains(t, denied, key)
		}
	}
	deniedInfo = callSocketFunction(t, commands, output, "retransmission-denied-info", retransmissionsName+" info", "0x3", 403)
	assert.NotContains(t, deniedInfo, "help")
	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), "SET 'grouped' = 5")
	}, 5*time.Second, 5*time.Millisecond, "first retransmission sample missing: %s", output.String())
	data = callSocketFunction(t, commands, output, "retransmission-data", retransmissionsName, "0x0013", 200)
	require.NoError(t, schema.Validate(data))
	assert.Equal(t, false, data["has_history"])
	assert.EqualValues(t, 0, data["expires"])
	assert.Equal(t, "latest_segments", data["default_sort_column"])
	assert.Equal(t, true, data["partial"])
	coverage = data["tcp_retransmission_coverage"].(map[string]any)
	assert.EqualValues(t, 5, coverage["latest_grouped"])
	assert.EqualValues(t, 3, coverage["latest_unattributed"])
	assert.EqualValues(t, 2, coverage["untracked"])
	rows = data["data"].([]any)
	require.Len(t, rows, 1)
	row = rows[0].([]any)
	require.Len(t, row, 10)
	assert.Equal(t, []any{"worker.service", "9007199254740993", "98765", "IPv6", "fe80::21%13", float64(8443), float64(5)}, row[:7])
	assert.Equal(t, row[7], coverage["window_grouped"])
	assert.Contains(t, data["retention_warning"], "TCP retransmission attribution is incomplete.")
	assert.Contains(t, data["retention_warning"], "Untracked opens since attach: 2.")

	info = callSocketFunction(t, commands, output, "accept-overflow-info", acceptOverflowMethod+" info", "0x0013", 200)
	require.NoError(t, schema.Validate(info))
	assert.Equal(t, false, info["has_history"])
	assert.Empty(t, info["accepted_params"])
	assert.Empty(t, info["required_params"])
	for _, key := range []string{"data", "columns", "tcp_accept_overflow_coverage", "retention_warning"} {
		assert.NotContains(t, info, key)
	}
	for i, mask := range []string{"0x0", "0x1", "0x3", "0x11"} {
		denied := callSocketFunction(t, commands, output, fmt.Sprintf("accept-overflow-denied-%d", i), acceptOverflowMethod, mask, 403)
		for _, key := range []string{"data", "columns", "tcp_accept_overflow_coverage", "retention_warning"} {
			assert.NotContains(t, denied, key)
		}
	}
	deniedInfo = callSocketFunction(t, commands, output, "accept-overflow-denied-info", acceptOverflowMethod+" info", "0x3", 403)
	assert.NotContains(t, deniedInfo, "help")
	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), "SET 'grouped' = 13")
	}, 5*time.Second, 5*time.Millisecond, "first accept overflow sample missing: %s", output.String())
	data = callSocketFunction(t, commands, output, "accept-overflow-data", acceptOverflowMethod, "0x0013", 200)
	require.NoError(t, schema.Validate(data))
	assert.Equal(t, false, data["has_history"])
	assert.EqualValues(t, 0, data["expires"])
	assert.Equal(t, "latest_overflows", data["default_sort_column"])
	assert.Equal(t, true, data["partial"])
	coverage = data["tcp_accept_overflow_coverage"].(map[string]any)
	assert.EqualValues(t, 13, coverage["latest_grouped"])
	assert.EqualValues(t, 7, coverage["latest_unattributed"])
	assert.EqualValues(t, 2, coverage["observation_errors"])
	rows = data["data"].([]any)
	require.Len(t, rows, 1)
	row = rows[0].([]any)
	require.Len(t, row, 11)
	assert.Equal(t, []any{"listener.service", "9007199254740993", "98765", "9007199254740995",
		"IPv6", "fe80::21%13", float64(8443), float64(13)}, row[:8])
	assert.Equal(t, row[8], coverage["window_grouped"])

	const dyncfgTest = "config ebpf-dev:collector:socket test socket"
	for name, tc := range map[string]struct {
		payload string
		status  int
	}{
		"enabled":               {payload: `{"collect_tcp_retransmissions":true}`, status: 200},
		"off":                   {payload: `{"collect_tcp_retransmissions":false,"function_only":true}`, status: 200},
		"null":                  {payload: `{"collect_tcp_retransmissions":null,"function_only":true}`, status: 200},
		"omitted":               {payload: `{}`, status: 200},
		"invalid-type":          {payload: `{"collect_tcp_retransmissions":"true"}`, status: 400},
		"function-only":         {payload: `{"collect_tcp_retransmissions":true,"function_only":true}`, status: 400},
		"accept-enabled":        {payload: `{"collect_tcp_accept_overflows":true}`, status: 200},
		"accept-off":            {payload: `{"collect_tcp_accept_overflows":false,"function_only":true}`, status: 200},
		"accept-null":           {payload: `{"collect_tcp_accept_overflows":null,"function_only":true}`, status: 200},
		"accept-invalid-string": {payload: `{"collect_tcp_accept_overflows":"true"}`, status: 400},
		"accept-invalid-number": {payload: `{"collect_tcp_accept_overflows":1}`, status: 400},
		"accept-function-only":  {payload: `{"collect_tcp_accept_overflows":true,"function_only":true}`, status: 400},
	} {
		uid := "config-" + name
		_, err := fmt.Fprintf(commands, "FUNCTION_PAYLOAD %s 5 %q 0xFFFF \"user=fixture\" application/json\n%s\nFUNCTION_PAYLOAD_END\n",
			uid, dyncfgTest, tc.payload)
		require.NoError(t, err)
		response := readSocketFunction(t, output, uid, dyncfgTest, tc.status)
		if strings.HasSuffix(name, "function-only") {
			assert.Contains(t, response["errorMessage"], "remove function_only: true")
		}
	}
	assert.EqualValues(t, 1, retransmissionAttaches.Load(), "DynCfg TEST must avoid attaching probes")
	assert.EqualValues(t, 1, acceptOverflowAttaches.Load(), "DynCfg TEST must avoid attaching probes")

	shutdown, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, proc.Terminate(shutdown))
	assert.Contains(t, output.String(), `FUNCTION_DEL GLOBAL "network-connection-failures"`)
	assert.Contains(t, output.String(), `FUNCTION_DEL GLOBAL "network-tcp-retransmissions"`)
	assert.Contains(t, output.String(), `FUNCTION_DEL GLOBAL "network-tcp-accept-overflows"`)
}

type functionWireSource struct{}

func (functionWireSource) Run(ctx context.Context, out chan<- []*confgroup.Group) {
	group := &confgroup.Group{
		Source: "socket-fixture",
		Configs: []confgroup.Config{{
			"module":                       "socket",
			"name":                         "socket",
			"update_every":                 1,
			"collect_tcp_outcomes":         true,
			"collect_tcp_retransmissions":  true,
			"collect_tcp_accept_overflows": true,
			"__source_type__":              "user",
			"__source__":                   "socket-fixture",
			"__provider__":                 "socket-fixture",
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
	return readSocketFunction(t, output, uid, command, status)
}

func readSocketFunction(t *testing.T, output *functionWireOutput, uid, command string, status int) map[string]any {
	t.Helper()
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

type wireRetransmissionReader struct{ retransmissionTestReader }

func (r *wireRetransmissionReader) Snapshot() (tcpretransmit.Counters, error) {
	r.counts.Grouped += r.groups[0].Count
	r.counts.Unattributed += r.unattributed
	return r.retransmissionTestReader.Snapshot()
}

type wireAcceptOverflowReader struct{ acceptOverflowTestReader }

func (r *wireAcceptOverflowReader) Snapshot() (tcpaccept.Counters, error) {
	r.counts.Grouped += r.groups[0].Count
	r.counts.Unattributed += r.unattributed
	return r.acceptOverflowTestReader.Snapshot()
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
