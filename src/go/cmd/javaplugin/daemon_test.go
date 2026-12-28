// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const (
	templateID         = "java:collector:java"
	pipelineTemplateID = "java:sd:jvm"
	pipelineID         = pipelineTemplateID + ":jvm"
)

type capture struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Write(p)
}

func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.String()
}

type testDaemon struct {
	in     io.WriteCloser
	out    capture
	stderr capture
}

// Exercise the same pluginconfig, discovery, restore and Function paths as
// the executable. No test may start a job that loads the agent, because the
// plugin would find the JVMs of this computer.
func startDaemon(t *testing.T, restore string, jobs ...java.Config) *testDaemon {
	t.Helper()
	return launchDaemon(t, os.Args[0], restore, jobs)
}

func launchDaemon(t *testing.T, executable, restore string, jobs []java.Config, env ...string) *testDaemon {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "etc")
	lib := filepath.Join(root, "lib")
	stock := filepath.Join(root, "stock")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "java"), 0700))
	require.NoError(t, os.Mkdir(lib, 0700))
	require.NoError(t, os.CopyFS(stock, os.DirFS("../../plugin/java/config")))
	if len(jobs) > 0 {
		data, err := yaml.Marshal(map[string]any{"jobs": jobs})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "java/java.conf"), data, 0600))
	}
	// Send QUIT before canceling the child. Bare EOF is a protocol failure.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDaemonChild$")
	cmd.Env = []string{"JAVA_TEST_DAEMON=1", "NETDATA_USER_CONFIG_DIR=" + dir, "NETDATA_STOCK_CONFIG_DIR=" + stock, "NETDATA_LIB_DIR=" + lib, "NETDATA_DYNCFG_RESTORE=" + restore}
	cmd.Env = append(cmd.Env, env...)
	cmd.Dir = root
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	d := &testDaemon{in: in}
	cmd.Stdout = &d.out
	cmd.Stderr = &d.stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if restore == "1" {
			_, _ = io.WriteString(in, "QUIT\n")
		}
		_ = in.Close()
		err := cmd.Wait()
		if t.Failed() || err != nil {
			t.Logf("plugin output: %.4096s\nstderr: %.2048s", d.out.String(), d.stderr.String())
		}
		require.NoError(t, err)
		saved, err := os.ReadDir(lib)
		require.NoError(t, err)
		require.Empty(t, saved, "the plugin keeps no state of its own")
	})
	return d
}

func TestDaemonChild(t *testing.T) {
	if os.Getenv("JAVA_TEST_DAEMON") == "" {
		return
	}
	buildinfo.UserConfigDir = os.Getenv("NETDATA_USER_CONFIG_DIR")
	os.Args = []string{"java.plugin", "1"}
	main()
}

func (d *testDaemon) wait(t *testing.T, pattern string) []string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	var match []string
	require.Eventually(t, func() bool {
		match = re.FindStringSubmatch(d.out.String())
		return match != nil
	}, 5*time.Second, 10*time.Millisecond, "waiting for %s", pattern)
	return match
}

func (d *testDaemon) request(t *testing.T, id, command string, status int, payload ...string) string {
	t.Helper()
	code, body := d.call(t, id, command, payload...)
	require.Equal(t, fmt.Sprint(status), code, body)
	return body
}

func (d *testDaemon) call(t *testing.T, id, command string, payload ...string) (status, body string) {
	t.Helper()
	var err error
	if len(payload) == 0 {
		_, err = fmt.Fprintf(d.in, "FUNCTION %s 5 %q 0xFFFF \"user=test\"\n", id, command)
	} else {
		_, err = fmt.Fprintf(d.in, "FUNCTION_PAYLOAD %s 5 %q 0xFFFF \"user=test\" application/json\n%s\nFUNCTION_PAYLOAD_END\n", id, command, payload[0])
	}
	require.NoError(t, err)
	res := d.wait(t, "(?s)FUNCTION_RESULT_BEGIN "+id+" ([^ ]+) [^\n]*\n(.*?)FUNCTION_RESULT_END")
	return res[1], strings.TrimSpace(res[2])
}

func TestDaemonRequiresRestore(t *testing.T) {
	d := startDaemon(t, "", ordersLoading)
	d.wait(t, "DISABLE\n")
	require.NotContains(t, d.out.String(), "CONFIG ")
}

func TestDaemonLoadsStockConfigWithAgentLogLevel(t *testing.T) {
	d := launchDaemon(t, os.Args[0], "1", nil, "NETDATA_LOG_LEVEL=debug")
	d.wait(t, "CONFIG "+templateID+" create ")
	// The Agent library names the file it searches for only at debug level.
	for _, line := range []string{"looking for 'java.conf'", "config successfully loaded"} {
		require.Eventually(t, func() bool {
			return strings.Contains(d.stderr.String(), line)
		}, 5*time.Second, 10*time.Millisecond, "waiting for log line %q", line)
	}
}

func TestDaemonPluginSwitches(t *testing.T) {
	launch := func(config string) *testDaemon {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "java.conf"), []byte(config), 0600))
		return launchDaemon(t, os.Args[0], "1", nil, "NETDATA_USER_CONFIG_DIR="+dir)
	}
	launch("enabled: no\n").wait(t, "DISABLE\n")

	// The Function doesn't need the module.
	d := launch("enabled: yes\nmodules:\n  java: no\n")
	d.requireApplications(t)
	require.NotContains(t, d.out.String(), "CONFIG ", "neither jobs nor discovery")
}

// requireApplications accepts a table or the reason why there is none, because the
// answer depends on this computer.
func (d *testDaemon) requireApplications(t *testing.T) {
	t.Helper()
	d.wait(t, `FUNCTION GLOBAL "java:applications" 5 [^\n]+ 0x0013 100 1`)
	status, answer := d.call(t, "data", "java:applications")
	if status == "200" {
		require.Contains(t, answer, `"columns"`)
		require.Contains(t, answer, `"data":[`)
	} else {
		require.Equal(t, "503", status)
		require.Contains(t, answer, `"errorMessage":"`)
	}
}

// Discovery may find JVMs of this computer. The jobs wait for a decision that no
// test gives.
func TestDaemonDiscoversByDefault(t *testing.T) {
	d := startDaemon(t, "1")
	d.wait(t, "CONFIG "+templateID+" create [^ ]+ template ")
	d.requireApplications(t)
	info := d.request(t, "info", "java:applications info after:-900 before:0", 200)
	require.NotContains(t, info, `"data"`)
	d.request(t, "post", "java:applications", 400, "")

	d.wait(t, "CONFIG "+pipelineID+" create accepted job ")
	d.request(t, "enable", "config "+pipelineID+" enable", 202)
	d.wait(t, "CONFIG "+pipelineID+" status running")
	form := d.request(t, "rule", "config "+pipelineID+" get", 200)
	require.Contains(t, form, `\"load\" \"never\"`)
	status, answer := d.call(t, "test", "config "+pipelineID+" test", form)
	if status != "200" {
		require.Equal(t, "422", status)
		_, list := d.call(t, "list", "java:applications")
		var unavailable struct{ ErrorMessage string }
		require.NoError(t, json.Unmarshal([]byte(list), &unavailable))
		require.Contains(t, answer, unavailable.ErrorMessage, "Test and Function give the same reason")
	}
}

func TestDaemonRunsWithoutStockFiles(t *testing.T) {
	d := launchDaemon(t, os.Args[0], "1", nil, "NETDATA_STOCK_CONFIG_DIR="+t.TempDir())
	d.wait(t, "CONFIG "+templateID+" create [^ ]+ template ")
	d.wait(t, "CONFIG "+pipelineTemplateID+" create [^ ]+ template ")
	d.requireApplications(t)
	require.NotContains(t, d.out.String(), "CONFIG "+templateID+":", "no job makes up for the missing file")
}

var (
	orders = java.Config{
		Name:        "orders@shop",
		Application: "orders",
		Service:     "shop",
	}
	ordersLoading = java.Config{
		Name:        "orders@shop",
		Application: "orders",
		Service:     "shop",
		Load:        "runtime",
	}
)

const (
	ordersID      = templateID + ":orders@shop"
	ordersNever   = `{"application":"orders","service":"shop","load":"never"}`
	ordersRuntime = `{"application":"orders","service":"shop","load":"runtime"}`
)

func TestDaemonJobFromFile(t *testing.T) {
	d := startDaemon(t, "1", orders)
	gen := d.wait(t, "CONFIG "+ordersID+" create [^\n]+ restore-v1 ([^ ]+) request")[1]
	job := "config " + ordersID + " "
	d.request(t, "pending", job+"enable restore-v1 "+gen+" 1", 503)
	d.request(t, "restore", job+"restore "+gen+" 2 enabled file", 202)
	d.wait(t, "CONFIG "+ordersID+" status running restore-v1 "+gen)
	require.JSONEq(t, ordersNever, d.request(t, "file", job+"get restore-v1 "+gen+" 3", 200))
	const unknownLoad = `{"application":"orders","service":"shop","load":"startup"}`
	answer := d.request(t, "invalid", job+"update restore-v1 "+gen+" 4", 422, unknownLoad)
	require.Contains(t, answer, "load must be")
	require.JSONEq(t, ordersNever, d.request(t, "after", job+"get restore-v1 "+gen+" 5", 200))
}

func TestDaemonSavedJobSupersedesFile(t *testing.T) {
	d := startDaemon(t, "1", ordersLoading)
	gen := d.wait(t, "CONFIG "+templateID+" create [^\n]+ restore-v1 ([^ ]+) template")[1]
	d.request(t, "restore", "config "+templateID+" restore "+gen+" 2 enabled saved orders@shop", 202, ordersNever)
	d.wait(t, "CONFIG "+ordersID+" status running restore-v1 s2")
	require.JSONEq(t, ordersNever, d.request(t, "saved", "config "+ordersID+" get restore-v1 s2 3", 200))
}

func TestDaemonRefusesWrongSavedJob(t *testing.T) {
	d := startDaemon(t, "1")
	gen := d.wait(t, "CONFIG "+templateID+" create [^\n]+ restore-v1 ([^ ]+) template")[1]
	d.request(t, "restore", "config "+templateID+" restore "+gen+" 2 enabled saved billing@shop", 202, ordersRuntime)
	d.wait(t, "CONFIG "+templateID+":billing@shop (create|status) failed ")
	require.NotContains(t, d.out.String(), "status running")
}

func TestDaemonStopsRespawnOnBinaryReplacement(t *testing.T) {
	// Replace only a disposable copy. The running image still refers to the old inode.
	binary, err := os.ReadFile(os.Args[0])
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "java.plugin")
	require.NoError(t, os.WriteFile(path, binary, 0700))
	d := launchDaemon(t, path, "1", []java.Config{orders})
	gen := d.wait(t, "CONFIG "+ordersID+" create [^\n]+ restore-v1 ([^ ]+) request")[1]
	d.request(t, "restore", "config "+ordersID+" restore "+gen+" 1 enabled file", 202)
	d.wait(t, "CONFIG "+ordersID+" status running restore-v1 "+gen)
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, binary, 0700))
	d.wait(t, "(?m)^DISABLE$")
}
