// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/ha"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMemberID   = "11111111-1111-4111-8111-111111111111"
	testMemberName = "poller-a"
	waitFor        = 5 * time.Second
)

type wire struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *wire) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.Write(p)
}

func (w *wire) String() string { w.mu.Lock(); defer w.mu.Unlock(); return w.buffer.String() }

// haAgent is an Agent composed like ha.plugin, driven over the plugins.d wire.
type haAgent struct {
	*agent.Agent
	input io.Writer
	wire  *wire
	done  chan error
	ids   atomic.Int64
}

// startAgent runs an Agent with the configuration in confDir and the state in stateDir.
func startAgent(t *testing.T, confDir, stateDir string) *haAgent {
	t.Helper()
	components := ha.New(ha.Dependencies{
		StateDir:   stateDir,
		MemberID:   testMemberID,
		MemberName: testMemberName,
	})
	a := &haAgent{
		Agent: agent.New(agent.Config{
			Name:                    "ha",
			VarLibDir:               t.TempDir(),
			PluginConfigDir:         []string{confDir},
			CollectorsConfigDir:     []string{confDir},
			ModuleRegistry:          components.Collectors,
			ProcessFunctions:        components.Functions,
			ShutdownTimeout:         time.Second,
			DisableServiceDiscovery: true,
			DiscoveryProviders:      []discovery.ProviderFactory{discoveryproviders.File(), discoveryproviders.Dummy()},
		}),
		wire: &wire{},
		done: make(chan error, 1),
	}
	reader, writer := io.Pipe()
	a.In, a.Out, a.input = reader, a.wire, writer
	ctx, cancel := context.WithCancel(context.Background())
	go func() { a.done <- a.RunContext(ctx); close(a.done) }()
	t.Cleanup(func() {
		cancel()
		_ = writer.Close()
		_ = reader.Close()
		select {
		case err, ok := <-a.done:
			if ok && err != nil {
				assert.ErrorIs(t, err, context.Canceled)
			}
		case <-time.After(waitFor):
			t.Error("Agent did not join")
		}
		if t.Failed() {
			t.Log(a.wire.String())
		}
	})
	return a
}

func (a *haAgent) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	require.NoError(t, a.Terminate(ctx))
	require.NoError(t, <-a.done)
}

// configDir writes ha.conf and a group.conf with the given jobs.
func configDir(t *testing.T, groupConf string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ha.conf"), []byte("modules:\n  group: yes\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "group.conf"), []byte(groupConf), 0o600))
	return dir
}

func (a *haAgent) waitWire(t *testing.T, substr string) {
	t.Helper()
	require.Eventually(t, func() bool { return strings.Contains(a.wire.String(), substr) }, waitFor, time.Millisecond,
		"wire never contained %q", substr)
}

// request sends one Function request, with payload as its body when set, and
// returns the response status and body.
func (a *haAgent) request(t *testing.T, command, payload string) (int, map[string]any) {
	t.Helper()
	id := fmt.Sprintf("req-%d", a.ids.Add(1))
	permissions := "0x1b"
	if strings.HasPrefix(command, "config ") {
		permissions = "0xFFFF"
	}
	line := fmt.Sprintf("FUNCTION %s 10 %q %s \"user=fixture\"\n", id, command, permissions)
	if payload != "" {
		line = fmt.Sprintf(
			"FUNCTION_PAYLOAD %s 10 %q %s \"user=fixture\" application/json\n%s\nFUNCTION_PAYLOAD_END\n",
			id, command, permissions, payload,
		)
	}
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(a.input, line)
		written <- err
	}()
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(waitFor):
		t.Fatal("Function ingress blocked")
	}
	begin := "FUNCTION_RESULT_BEGIN " + id + " "
	var header, body string
	require.Eventually(t, func() bool {
		_, response, ok := strings.Cut(a.wire.String(), begin)
		if !ok {
			return false
		}
		header, response, ok = strings.Cut(response, "\n")
		if !ok {
			return false
		}
		body, _, ok = strings.Cut(response, "FUNCTION_RESULT_END")
		return ok
	}, waitFor, time.Millisecond, "no result for %q", command)
	code, _, _ := strings.Cut(header, " ")
	status, err := strconv.Atoi(code)
	require.NoError(t, err)
	if !strings.HasPrefix(command, "ha-status") {
		t.Logf("%s -> %d", command, status)
	}
	var response map[string]any
	if strings.TrimSpace(body) != "" {
		require.NoError(t, json.Unmarshal([]byte(body), &response), "body of %q: %s", command, body)
	}
	return status, response
}

// enable answers a job's CONFIG create the way the Agent does: it enables the job.
func (a *haAgent) enable(t *testing.T, id string) {
	t.Helper()
	a.waitWire(t, "CONFIG "+id+" create ")
	a.mustRequest(t, "config "+id+" enable", "")
}

// mustRequest requires a successful (2xx) answer.
func (a *haAgent) mustRequest(t *testing.T, command, payload string) map[string]any {
	t.Helper()
	status, response := a.request(t, command, payload)
	require.Truef(t, status >= 200 && status < 300, "%q answered %d: %v", command, status, response)
	return response
}

type memberRow struct {
	Member, MemberID, Role string
	Epoch                  uint64
}

// groups returns the status Function's rows by group.
func (a *haAgent) groups(t *testing.T) map[string]memberRow {
	t.Helper()
	response := a.mustRequest(t, "ha-status", "")
	columns := response["columns"].(map[string]any)
	index := func(name string) int { return int(columns[name].(map[string]any)["index"].(float64)) }
	rows := map[string]memberRow{}
	for _, raw := range response["data"].([]any) {
		row := raw.([]any)
		rows[row[index("Group")].(string)] = memberRow{
			Member:   row[index("Member")].(string),
			MemberID: row[index("Member ID")].(string),
			Role:     row[index("Role")].(string),
			Epoch:    uint64(row[index("Takeover Epoch")].(float64)),
		}
	}
	return rows
}

// waitEpochs waits until the running groups and their epochs are exactly want.
func (a *haAgent) waitEpochs(t *testing.T, want map[string]uint64) {
	t.Helper()
	var got map[string]uint64
	ok := assert.Eventually(t, func() bool {
		got = map[string]uint64{}
		for name, row := range a.groups(t) {
			got[name] = row.Epoch
		}
		return assert.ObjectsAreEqual(want, got)
	}, waitFor, 10*time.Millisecond)
	require.Truef(t, ok, "running groups: want %v, got %v", want, got)
}

func active(member string) memberRow {
	return memberRow{
		Member:   member,
		MemberID: testMemberID,
		Role:     "active",
	}
}

// A file-configured group and two Dynamic Configuration groups run side by side,
// and every configuration command behaves as for any per-job module. Every
// replacement of a group's runtime raises its own epoch only.
func TestDynamicConfiguration(t *testing.T) {
	stateDir := t.TempDir()
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), stateDir)
	a.waitWire(t, "CONFIG ha:collector:group create")
	a.waitWire(t, `FUNCTION GLOBAL "ha-status"`)
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})

	schema := a.mustRequest(t, "config ha:collector:group schema", "")
	assert.Contains(t, schema, "jsonSchema")

	// test validates on a throwaway instance: no runtime, no state file.
	a.mustRequest(t, "config ha:collector:group test probe", `{"update_every":1}`)
	status, _ := a.request(t, "config ha:collector:group test a/b", `{"update_every":1}`)
	assert.GreaterOrEqual(t, status, 400, "an unsafe group name is rejected")
	_, err := os.Lstat(filepath.Join(stateDir, "ha", "probe.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	for _, group := range []string{"dc1", "dc2"} {
		a.mustRequest(t, "config ha:collector:group add "+group, `{"update_every":1}`)
		a.enable(t, "ha:collector:group:"+group)
	}
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 1, "dc2": 1})

	got := a.mustRequest(t, "config ha:collector:group:dc1 get", "")
	assert.Equal(t, float64(1), got["update_every"])

	a.mustRequest(t, "config ha:collector:group:dc1 update", `{"update_every":2}`)
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 2, "dc2": 1})
	got = a.mustRequest(t, "config ha:collector:group:dc1 get", "")
	assert.Equal(t, float64(2), got["update_every"])

	a.mustRequest(t, "config ha:collector:group:dc2 restart", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 2, "dc2": 2})

	a.mustRequest(t, "config ha:collector:group:dc1 disable", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc2": 2})
	a.mustRequest(t, "config ha:collector:group:dc1 enable", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 3, "dc2": 2})

	a.mustRequest(t, "config ha:collector:group:dc2 remove", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 3})

	assert.Equal(t, map[string]memberRow{
		"files": withEpoch(active(testMemberName), 1),
		"dc1":   withEpoch(active(testMemberName), 3),
	}, a.groups(t))

	// Each group's epoch is in its own file, kept after removal.
	for group, epoch := range map[string]string{"files": "1", "dc1": "3", "dc2": "2"} {
		data, err := os.ReadFile(filepath.Join(stateDir, "ha", group+".json"))
		require.NoError(t, err)
		assert.JSONEq(t, `{"takeover_epoch":`+epoch+`}`, string(data), group)
	}
	a.stop(t)
}

func withEpoch(row memberRow, epoch uint64) memberRow {
	row.Epoch = epoch
	return row
}

// The epoch survives a plugin restart: a new process over the same state
// directory continues from the persisted value.
func TestEpochSurvivesPluginRestart(t *testing.T) {
	stateDir := t.TempDir()
	confDir := configDir(t, "jobs:\n  - name: files\n")
	for want := uint64(1); want <= 2; want++ {
		a := startAgent(t, confDir, stateDir)
		a.enable(t, "ha:collector:group:files")
		a.waitEpochs(t, map[string]uint64{"files": want})
		a.stop(t)
	}
}

// With no group configured the plugin stays up and serves an empty status.
func TestNoGroupKeepsThePluginRunning(t *testing.T) {
	a := startAgent(t, configDir(t, "jobs: []\n"), t.TempDir())
	a.waitWire(t, "CONFIG ha:collector:group create")
	a.waitWire(t, `FUNCTION GLOBAL "ha-status"`)
	assert.Empty(t, a.groups(t))
	a.stop(t)
	assert.NotContains(t, a.wire.String(), "DISABLE")
}

// The status Function answers info and data requests the way the Cloud UI sends
// them, and the answers satisfy the Function UI schema.
func TestStatusFunctionSatisfiesUISchema(t *testing.T) {
	schema := uiSchema(t)
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), t.TempDir())
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})
	for name, test := range map[string]struct{ command, payload string }{
		"info": {command: "ha-status info"},
		"data": {command: "ha-status"},
		"body": {command: "ha-status", payload: `{"timeout":120000,"last":200}`},
	} {
		t.Run(name, func(t *testing.T) {
			response := a.mustRequest(t, test.command, test.payload)
			require.NoError(t, schema.Validate(response))
		})
	}
	a.stop(t)
}

func uiSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile("../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	var doc any
	require.NoError(t, json.Unmarshal(raw, &doc))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("schema.json", doc))
	compiled, err := compiler.Compile("schema.json")
	require.NoError(t, err)
	return compiled
}
