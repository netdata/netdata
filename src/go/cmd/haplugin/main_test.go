// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/cmd/internal/discoveryproviders"
	"github.com/netdata/netdata/go/plugins/cmd/internal/secretproviders"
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
	secrets, err := secretproviders.Default()
	require.NoError(t, err)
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
			DynCfgSection:           components.DynCfgSection,
			DisableVnodes:           components.DisableVnodes,
			Secrets:                 secrets,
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
	permissions := "0x1b"
	if strings.HasPrefix(command, "config ") {
		permissions = "0xFFFF"
	}
	return a.requestAs(t, permissions, command, payload)
}

// requestAs sends one Function request with the given access mask.
func (a *haAgent) requestAs(t *testing.T, permissions, command, payload string) (int, map[string]any) {
	t.Helper()
	id := fmt.Sprintf("req-%d", a.ids.Add(1))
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

// groups returns the status Function's local member rows by group.
func (a *haAgent) groups(t *testing.T) map[string]memberRow {
	t.Helper()
	response := a.mustRequest(t, "ha-status", "")
	columns := response["columns"].(map[string]any)
	index := func(name string) int { return int(columns[name].(map[string]any)["index"].(float64)) }
	rows := map[string]memberRow{}
	for _, raw := range response["data"].([]any) {
		row := raw.([]any)
		if row[index("Local")] != "yes" {
			continue
		}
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
	a.waitEpochsUntil(t, want, time.Now().Add(waitFor), 10*time.Millisecond)
}

func (a *haAgent) waitEpochsUntil(t *testing.T, want map[string]uint64, deadline time.Time, poll time.Duration) {
	t.Helper()
	// The first running group publishes the status route. Wait for a fresh announcement after withdrawal.
	require.Eventually(t, func() bool {
		wire := a.wire.String()
		announced := strings.LastIndex(wire, `FUNCTION GLOBAL "ha-status"`)
		return announced > strings.LastIndex(wire, `FUNCTION_DEL GLOBAL "ha-status"`)
	}, time.Until(deadline), time.Millisecond)
	// Keep the status request on the test goroutine so it cannot race cleanup on timeout.
	for {
		got := make(map[string]uint64)
		for name, row := range a.groups(t) {
			got[name] = row.Epoch
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("deadline expired waiting for running groups: want %v, got %v", want, got)
		}
		if maps.Equal(want, got) {
			return
		}
		time.Sleep(poll)
	}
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
// replacement of a group's runtime keeps its role and epoch; a plugin restart raises it.
func TestDynamicConfiguration(t *testing.T) {
	stateDir := t.TempDir()
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), stateDir)
	a.waitWire(t, "CONFIG ha:collector:group create")
	a.waitWire(t, "CONFIG ha:collector:group:files create ")
	a.checkFunctions(t, 0, 0)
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

	// Groups have their own Dynamic Configuration section, apart from collectors.
	a.waitWire(t, "CONFIG ha:collector:group create accepted template /collectors/ha/HighAvailability ")
	a.waitWire(t, "CONFIG ha:collector:group:files create accepted job /collectors/ha/HighAvailability ")
	a.waitWire(t, "CONFIG ha:collector:group:dc1 create accepted job /collectors/ha/HighAvailability ")
	assert.NotContains(t, a.wire.String(), "/collectors/ha/Jobs")

	got := a.mustRequest(t, "config ha:collector:group:dc1 get", "")
	assert.Equal(t, float64(1), got["update_every"])

	// A replacement within the carry-over lifetime keeps the member's role and epoch.
	a.mustRequest(t, "config ha:collector:group:dc1 update", `{"update_every":2}`)
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 1, "dc2": 1})
	got = a.mustRequest(t, "config ha:collector:group:dc1 get", "")
	assert.Equal(t, float64(2), got["update_every"])

	a.mustRequest(t, "config ha:collector:group:dc2 restart", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 1, "dc2": 1})

	a.mustRequest(t, "config ha:collector:group:dc1 disable", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc2": 1})
	a.mustRequest(t, "config ha:collector:group:dc1 enable", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 1, "dc2": 1})

	a.mustRequest(t, "config ha:collector:group:dc2 remove", "")
	a.waitEpochs(t, map[string]uint64{"files": 1, "dc1": 1})

	assert.Equal(t, map[string]memberRow{
		"files": withEpoch(active(testMemberName), 1),
		"dc1":   withEpoch(active(testMemberName), 1),
	}, a.groups(t))

	// Each group's epoch is in its own file, kept after removal.
	for group, epoch := range map[string]string{"files": "1", "dc1": "1", "dc2": "1"} {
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

// Groups report into no virtual node, so the plugin registers no vnode entry:
// its startup output has the group template and the secret store templates
// only, 'vnodes/' is not read, vnode commands find no handler, and a group
// that names a vnode is rejected: an add answers 400, and a file group fails
// when enabled and its restart answers the reason.
func TestNoVnodeEntry(t *testing.T) {
	confDir := configDir(t, "jobs:\n  - name: files\n  - name: nodeful\n    vnode: remote\n")
	require.NoError(t, os.Mkdir(filepath.Join(confDir, "vnodes"), 0o700))
	nodes := "- hostname: remote\n  guid: 22222222-2222-2222-2222-222222222222\n"
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "vnodes", "nodes.yaml"), []byte(nodes), 0o600))
	a := startAgent(t, confDir, t.TempDir())
	a.waitWire(t, "CONFIG ha:collector:group create accepted template /collectors/ha/HighAvailability ")
	a.waitWire(t, " template /collectors/ha/SecretStores ")
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})

	status, _ := a.request(t, "config ha:vnode schema", "")
	assert.Equal(t, 404, status)
	const rejected = `job output: vnode "remote": plugin "ha" has no virtual nodes`
	status, body := a.request(t, "config ha:collector:group add dc1", `{"update_every":1,"vnode":"remote"}`)
	assert.Equal(t, 400, status)
	assert.Equal(t, rejected, body["errorMessage"])
	a.mustRequest(t, "config ha:collector:group:nodeful enable", "")
	a.waitWire(t, "CONFIG ha:collector:group:nodeful status failed")
	status, body = a.request(t, "config ha:collector:group:nodeful restart", "")
	assert.Equal(t, 400, status)
	assert.Equal(t, rejected, body["errorMessage"])
	a.waitEpochs(t, map[string]uint64{"files": 1})

	wire := a.wire.String()
	assert.NotContains(t, wire, "/collectors/ha/Vnodes")
	assert.NotContains(t, wire, "ha:vnode")
	assert.NotContains(t, wire, "ha:collector:group:dc1")
	a.stop(t)
}

func (a *haAgent) checkFunctions(t *testing.T, announcements, withdrawals int) {
	t.Helper()
	wire := a.wire.String()
	for _, name := range []string{"ha-status", "ha-takeover", "ha-standby", "ha-resume"} {
		assert.Equal(t, announcements, strings.Count(wire, `FUNCTION GLOBAL "`+name+`"`), name)
		assert.Equal(t, withdrawals, strings.Count(wire, `FUNCTION_DEL GLOBAL "`+name+`"`), name)
		code, _ := a.requestAs(t, "0x7b", name, "")
		if announcements == withdrawals {
			assert.Equal(t, 404, code, name)
		} else {
			assert.Equal(t, 200, code, name)
		}
	}
}

// With no group configured the plugin stays up for Dynamic Configuration.
func TestNoGroupKeepsThePluginRunning(t *testing.T) {
	a := startAgent(t, configDir(t, "jobs: []\n"), t.TempDir())
	a.waitWire(t, "CONFIG ha:collector:group create")
	a.checkFunctions(t, 0, 0)
	a.stop(t)
	assert.NotContains(t, a.wire.String(), "DISABLE")
}

func TestFunctionsFollowRunningGroups(t *testing.T) {
	a := startAgent(t, configDir(t, "jobs: []\n"), t.TempDir())
	a.waitWire(t, "CONFIG ha:collector:group create")
	const group = "ha:collector:group:"
	for _, name := range []string{"first", "second"} {
		a.mustRequest(t, "config ha:collector:group add "+name, `{"update_every":1}`)
	}
	a.checkFunctions(t, 0, 0)
	a.enable(t, group+"first")
	a.waitEpochs(t, map[string]uint64{"first": 1})
	a.checkFunctions(t, 1, 0)
	a.enable(t, group+"second")
	a.waitEpochs(t, map[string]uint64{"first": 1, "second": 1})
	a.mustRequest(t, "config "+group+"first remove", "")
	a.waitEpochs(t, map[string]uint64{"second": 1})
	a.checkFunctions(t, 1, 0)
	a.mustRequest(t, "config "+group+"second disable", "")
	a.checkFunctions(t, 1, 1)
	a.enable(t, group+"second")
	a.waitEpochs(t, map[string]uint64{"second": 1})
	a.checkFunctions(t, 2, 1)
	a.mustRequest(t, "config "+group+"second restart", "")
	a.checkFunctions(t, 3, 2)
	a.mustRequest(t, "config "+group+"second remove", "")
	a.checkFunctions(t, 3, 3)
	a.stop(t)
}

func TestFailedStartupDoesNotAnnounceFunctions(t *testing.T) {
	stateDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(stateDir, "ha"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "ha", "files.json"), []byte("{"), 0o600))
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), stateDir)
	a.enable(t, "ha:collector:group:files")
	a.waitWire(t, "CONFIG ha:collector:group:files status failed")
	a.checkFunctions(t, 0, 0)
	a.stop(t)
}

// The status Function answers info and data requests the way the Cloud UI sends
// them, and the answers satisfy the Function UI schema.
func TestStatusFunctionSatisfiesUISchema(t *testing.T) {
	schema := uiSchema(t)
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), t.TempDir())
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})
	for name, test := range map[string]struct {
		command, payload string
		// column is one the requested view has and the other view lacks.
		column string
	}{
		"info":       {command: "ha-status info"},
		"data":       {command: "ha-status", column: "Member"},
		"body":       {command: "ha-status", payload: `{"timeout":120000,"last":200}`, column: "Member"},
		"units":      {command: "ha-status view:units", column: "Candidate Count"},
		"units body": {command: "ha-status", payload: `{"timeout":120000,"selections":{"view":["units"]}}`, column: "Candidate Count"},
	} {
		t.Run(name, func(t *testing.T) {
			response := a.mustRequest(t, test.command, test.payload)
			require.NoError(t, schema.Validate(response))
			if test.column != "" {
				columns, ok := response["columns"].(map[string]any)
				require.True(t, ok, "no columns")
				assert.Contains(t, columns, test.column)
			}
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

// A secret reference in the key stays a reference in DynCfg output, and the key
// never reaches the wire.
func TestKeyStaysAReference(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))
	t.Setenv("HA_TEST_GROUP_KEY", key)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listen := l.Addr().String()
	require.NoError(t, l.Close())

	a := startAgent(t, configDir(t, "jobs: []\n"), t.TempDir())
	a.waitWire(t, "CONFIG ha:collector:group create")
	cfg := fmt.Sprintf(`{"update_every":1,"hold_down":2,"listen":%q,"key":"${env:HA_TEST_GROUP_KEY}"}`, listen)
	a.mustRequest(t, "config ha:collector:group add net", cfg)
	a.enable(t, "ha:collector:group:net")
	a.waitEpochs(t, map[string]uint64{"net": 1})

	got := a.mustRequest(t, "config ha:collector:group:net get", "")
	assert.Equal(t, "${env:HA_TEST_GROUP_KEY}", got["key"])
	a.mustRequest(t, "ha-status", "")
	a.stop(t)
	assert.NotContains(t, a.wire.String(), key)
}

// The Agent log shows a group's role changes, its listener failing and then listening as written, also when the key
// and the listen address are secret references, for which the framework redacts every other line of the job; no
// configured value but the group name appears.
func TestGroupLogLines(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))
	t.Setenv("HA_TEST_GROUP_KEY", key)
	tests := map[string]struct {
		references bool
	}{
		"key and listen as secret references": {references: true},
		"literal key and listen":              {references: false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// The port is taken until the group has failed to open its listener once.
			busy := holdPeerPort(t)
			listen := busy.Addr().String()
			t.Cleanup(func() { _ = busy.Close() })
			keyValue, listenValue := key, listen
			if test.references {
				t.Setenv("HA_TEST_GROUP_LISTEN", listen)
				keyValue, listenValue = "${env:HA_TEST_GROUP_KEY}", "${env:HA_TEST_GROUP_LISTEN}"
			}
			conf := fmt.Sprintf("jobs:\n  - name: roles\n    hold_down: 2\n    failure_timeout: 2s\n    listen: %q\n"+
				"    key: %q\n", listenValue, keyValue)

			logged := captureStderr(t)
			a := startAgent(t, configDir(t, conf), t.TempDir())
			a.enable(t, "ha:collector:group:roles")
			const (
				failing   = `msg="group roles: cannot open the peer listener; ha-status shows the error"`
				listening = `msg="group roles: listening for peers"`
			)
			require.Eventually(t, func() bool { return strings.Contains(logged(), failing) }, 10*time.Second,
				50*time.Millisecond, "the listener failure is logged")
			require.NoError(t, busy.Close())
			require.Eventually(t, func() bool { return strings.Contains(logged(), listening) }, 10*time.Second,
				50*time.Millisecond, "the listener is logged once open")
			a.waitEpochs(t, map[string]uint64{"roles": 1})
			a.stop(t)

			log := logged()
			assert.Contains(t, log, `msg="group roles: member poller-a is pending with takeover epoch 0"`)
			assert.Contains(t, log, `msg="group roles: member poller-a is active with takeover epoch 1"`)
			assert.NotContains(t, log, key)
			assert.NotContains(t, log, listen)
			assert.NotContains(t, a.wire.String(), key)
		})
	}
}

// holdPeerPort returns a TCP listener on a loopback port whose UDP port is free too, as a group's peer listener needs
// both. A port the kernel picks for TCP can be one Windows does not let UDP bind, and the group would then fail on
// every retry after the listener closes, so explicit ports are probed in random order instead.
func holdPeerPort(t *testing.T) net.Listener {
	t.Helper()
	const firstPort, attempts = 32768, 100
	var lastErr error
	for range attempts {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(firstPort+rand.IntN(65536-firstPort)))
		tcp, err := net.Listen("tcp4", addr)
		if err != nil {
			lastErr = err
			continue
		}
		udp, err := net.ListenPacket("udp4", addr)
		if err != nil {
			lastErr = err
			_ = tcp.Close()
			continue
		}
		_ = udp.Close()
		return tcp
	}
	t.Fatalf("no loopback port free for TCP and UDP after %d attempts: %v", attempts, lastErr)
	return nil
}

// captureStderr sends what the plugin logs from now on to a file, and returns a function that reads it. The logger
// writes to the os.Stderr of the time it is created, so the Agent must start after this call.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = stderr
		_ = f.Close()
	})
	return func() string {
		data, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		return string(data)
	}
}

// assertGroupList checks a control Function's group list: None, the default, then the choice of files.
func assertGroupList(t *testing.T, response map[string]any, name string) {
	t.Helper()
	params := response["required_params"].([]any)
	require.Len(t, params, 1, name)
	param := params[0].(map[string]any)
	options := param["options"].([]any)
	require.Len(t, options, 2, name)
	choice := options[1].(map[string]any)
	assert.True(t, strings.HasPrefix(choice["id"].(string), "files:"), name)
	param["options"] = nil
	assert.Equal(t, map[string]any{
		"id":      "group",
		"name":    "Target group",
		"help":    "High availability group to apply the request to; None changes nothing and lists the running groups",
		"type":    "select",
		"options": nil,
	}, param, name)
	assert.Equal(t, map[string]any{"id": ":none", "name": "None", "defaultSelected": true}, options[0], name)
	assert.Equal(t, "files", choice["name"], name)
	assert.Equal(t, []any{"group"}, response["accepted_params"], name)
}

// filesChoice returns the choice of files in the group list of a control Function's info response.
func filesChoice(t *testing.T, a *haAgent, function string) string {
	t.Helper()
	status, response := a.requestAs(t, "0x7b", function+" info", "")
	require.Equal(t, 200, status)
	options := response["required_params"].([]any)[0].(map[string]any)["options"].([]any)
	return options[1].(map[string]any)["id"].(string)
}

// The dashboard re-sends its request on every refresh: a choice of the group list applies once, and a choice listed
// before the group changed, or before a plugin restart, changes nothing. A re-sent request shows the member's current
// role, and its answer lists the choice the dashboard keeps selected under a name.
func TestControlFunctionsDashboardChoice(t *testing.T) {
	stateDir := t.TempDir()
	confDir := configDir(t, "jobs:\n  - name: files\n")
	a := startAgent(t, confDir, stateDir)
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})

	const (
		stale   = "not applied: this choice is out of date"
		applied = ", applied at "
	)
	dashboard := func(choice string) string {
		return `{"selections":{"group":["` + choice + `"],"Role":["active"]},"query":"fil","timeout":120000,"last":200}`
	}
	send := func(a *haAgent, function, payload string) (role, result string, epoch float64) {
		t.Helper()
		status, response := a.requestAs(t, "0x7b", function, payload)
		require.Equal(t, 200, status, response)
		columns := response["columns"].(map[string]any)
		index := func(name string) int { return int(columns[name].(map[string]any)["index"].(float64)) }
		rows := response["data"].([]any)
		require.Len(t, rows, 1)
		row := rows[0].([]any)
		return row[index("Role")].(string), row[index("Result")].(string), row[index("Takeover Epoch")].(float64)
	}
	// listed returns the group list of the answer to a request, as ID and name pairs.
	listed := func(a *haAgent, function, payload string) [][2]string {
		t.Helper()
		status, response := a.requestAs(t, "0x7b", function, payload)
		require.Equal(t, 200, status, response)
		var pairs [][2]string
		for _, o := range response["required_params"].([]any)[0].(map[string]any)["options"].([]any) {
			option := o.(map[string]any)
			pairs = append(pairs, [2]string{option["id"].(string), option["name"].(string)})
		}
		return pairs
	}

	standbyChoice := filesChoice(t, a, "ha-standby")
	standby := dashboard(standbyChoice)
	role, result, _ := send(a, "ha-standby", standby)
	assert.Equal(t, "forced_standby", role)
	assert.Equal(t, "forced standby", result)
	a.checkFunctions(t, 1, 0)
	for range 2 {
		role, result, _ = send(a, "ha-standby", standby)
		assert.Equal(t, "forced_standby", role)
		assert.True(t, strings.HasPrefix(result, "forced standby"+applied), result)
		assert.True(t, strings.HasSuffix(result, " UTC; choose files again to repeat it"), result)
	}
	assert.Equal(t, [][2]string{
		{":none", "None"},
		{filesChoice(t, a, "ha-standby"), "files"},
		{standbyChoice, "files (applied)"},
	}, listed(a, "ha-standby", standby))

	// A resume from elsewhere is not undone by the standby page still refreshing, which keeps answering what its
	// choice did and shows the role the member has now.
	role, _, _ = send(a, "ha-resume group:files", "")
	assert.Equal(t, "pending", role)
	role, result, _ = send(a, "ha-standby", standby)
	assert.True(t, strings.HasPrefix(result, "forced standby"+applied), result)
	assert.Equal(t, "pending", role, "the member is not held again")

	takeover := dashboard(filesChoice(t, a, "ha-takeover"))
	role, result, epoch := send(a, "ha-takeover", takeover)
	assert.Equal(t, "active", role)
	assert.Equal(t, "active", result)
	assert.Equal(t, float64(2), epoch)
	// A sole group restart withdraws and republishes the routes. The handler retains the applied choice.
	a.mustRequest(t, "config ha:collector:group:files restart", "")
	role, result, epoch = send(a, "ha-takeover", takeover)
	assert.Equal(t, "active", role)
	assert.True(t, strings.HasPrefix(result, "active"+applied), result)
	assert.Equal(t, float64(2), epoch)

	// A choice listed before a plugin restart changes nothing after it, though its request would apply.
	restoredChoice := filesChoice(t, a, "ha-standby")
	restored := dashboard(restoredChoice)
	a.stop(t)
	a = startAgent(t, confDir, stateDir)
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 3})
	role, result, _ = send(a, "ha-standby", restored)
	assert.Equal(t, "active", role)
	assert.True(t, strings.HasPrefix(result, stale), result)
	assert.Equal(t, [][2]string{
		{":none", "None"},
		{filesChoice(t, a, "ha-standby"), "files"},
		{restoredChoice, "files (out of date)"},
	}, listed(a, "ha-standby", restored))
	a.stop(t)
}

// The operator Functions change nothing unless an admin call names a running group; applied requests answer with the
// state they left. The dashboard's requests carry the group selector's choice under selections, None by default.
func TestControlFunctions(t *testing.T) {
	schema := uiSchema(t)
	a := startAgent(t, configDir(t, "jobs:\n  - name: files\n"), t.TempDir())
	a.enable(t, "ha:collector:group:files")
	a.waitEpochs(t, map[string]uint64{"files": 1})

	const admin, member = "0x7b", "0x1b"
	dashboard := func(group string) string {
		return `{"selections":{"group":["` + group + `"]},"timeout":120000,"last":200}`
	}
	tests := []struct {
		name, permissions, command, payload string
		wantStatus                          int
		wantRole, wantResult                string
		// wantEpoch, when set, is the takeover epoch the request left: a repeated takeover keeps it.
		wantEpoch float64
	}{
		{name: "info", permissions: member, command: "ha-standby info", wantStatus: 200, wantRole: "active"},
		{name: "member access", permissions: member, command: "ha-standby group:files", wantStatus: 403},
		{name: "no group", permissions: admin, command: "ha-resume", wantStatus: 200, wantRole: "active"},
		{name: "dashboard default takeover", permissions: admin, command: "ha-takeover", payload: dashboard(":none"),
			wantStatus: 200, wantRole: "active"},
		{name: "dashboard default standby", permissions: admin, command: "ha-standby", payload: dashboard(":none"),
			wantStatus: 200, wantRole: "active"},
		{name: "dashboard default resume", permissions: admin, command: "ha-resume", payload: dashboard(":none"),
			wantStatus: 200, wantRole: "active"},
		{name: "empty group", permissions: admin, command: "ha-standby group:", wantStatus: 400},
		{name: "unknown group", permissions: admin, command: "ha-takeover group:other", wantStatus: 404},
		{name: "takeover when active", permissions: admin, command: "ha-takeover group:files", wantStatus: 200,
			wantRole: "active", wantResult: "already active"},
		{name: "resume when not held", permissions: admin, command: "ha-resume group:files", wantStatus: 200,
			wantRole: "active", wantResult: "not in forced standby"},
		{name: "standby", permissions: admin, command: "ha-standby group:files", wantStatus: 200,
			wantRole: "forced_standby", wantResult: "forced standby"},
		{name: "standby again", permissions: admin, command: "ha-standby group:files", wantStatus: 200,
			wantRole: "forced_standby", wantResult: "already in forced standby"},
		{name: "resume", permissions: admin, command: "ha-resume group:files", wantStatus: 200,
			wantRole: "pending", wantResult: "resumed: pending"},
		{name: "standby before a takeover", permissions: admin, command: "ha-standby group:files", wantStatus: 200,
			wantRole: "forced_standby", wantResult: "forced standby"},
		{name: "takeover ends the hold", permissions: admin, command: "ha-takeover group:files", wantStatus: 200,
			wantRole: "active", wantResult: "active, forced standby ended", wantEpoch: 2},
		{name: "takeover again", permissions: admin, command: "ha-takeover group:files", wantStatus: 200,
			wantRole: "active", wantResult: "already active", wantEpoch: 2},
	}
	for _, test := range tests {
		status, response := a.requestAs(t, test.permissions, test.command, test.payload)
		require.Equal(t, test.wantStatus, status, test.name)
		if status != 200 {
			continue
		}
		require.NoError(t, schema.Validate(response), test.name)
		assertGroupList(t, response, test.name)
		columns := response["columns"].(map[string]any)
		index := func(name string) int { return int(columns[name].(map[string]any)["index"].(float64)) }
		rows := response["data"].([]any)
		require.Len(t, rows, 1, test.name)
		row := rows[0].([]any)
		assert.Equal(t, test.wantRole, row[index("Role")], test.name)
		assert.Equal(t, test.wantResult, row[index("Result")], test.name)
		if test.wantEpoch != 0 {
			assert.Equal(t, test.wantEpoch, row[index("Takeover Epoch")], test.name)
		}
	}
	a.stop(t)
}

// The Agent replays every saved Dynamic Configuration group as soon as the plugin registers the group template. This
// measures how long the plugin takes from its start to that moment, and from then until every replayed group runs:
// the whole path the ownership service's start window, counted from the process start, must cover. The requests are
// sent one after another, as a slower stand-in for the Agent's replay; the groups have no listener.
func TestReplayedGroupsStartWithinTheStartWindow(t *testing.T) {
	// Match ownersvc.undecidedGrace. The first epoch of each group must be durable before it
	// appears in ha-status, and the state writes can take several seconds on Windows.
	const startWindow = 30 * time.Second
	for _, groups := range []int{5, 50} {
		t.Run(fmt.Sprintf("%d groups", groups), func(t *testing.T) {
			confDir, stateDir := configDir(t, ""), t.TempDir()
			started := time.Now()
			a := startAgent(t, confDir, stateDir)
			a.waitWire(t, "CONFIG ha:collector:group create")
			start := time.Now()
			t.Logf("group template registered %v after the plugin started", start.Sub(started))
			want := make(map[string]uint64, groups)
			for i := range groups {
				name := fmt.Sprintf("dc%02d", i)
				a.mustRequest(t, "config ha:collector:group add "+name, `{"update_every":1}`)
				a.enable(t, "ha:collector:group:"+name)
				want[name] = 1
			}
			// Each status response includes every group and stays in the captured wire.
			a.waitEpochsUntil(t, want, started.Add(startWindow), 100*time.Millisecond)
			t.Logf("%d replayed groups running %v after the template, %v after the plugin started",
				groups, time.Since(start), time.Since(started))
			a.stop(t)
		})
	}
}
