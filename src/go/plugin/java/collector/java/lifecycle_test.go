// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/file"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

const testJobID = "java:collector:java"

const (
	jobOn  = `{"live_instrumentation":true,"include":"*"}`
	jobOff = `{"live_instrumentation":false,"include":"*"}`
)

// plugin is java.plugin with the real job manager and a fake host.
type plugin struct {
	t     *testing.T
	host  *host.Host
	agent *agent.Agent
	// service ends the host part unexpectedly on request.
	service *failingService
	in      *io.PipeWriter
	out     output
	ended   <-chan error
	calls   int
}

// failingService runs the host part with a context that can make it panic.
type failingService struct {
	*host.Host
	ctx failingContext
}

func (s *failingService) Run(ctx context.Context) {
	s.ctx.Context = ctx
	s.Host.Run(&s.ctx)
}

type output struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.data.Write(p)
}

func (o *output) from(offset int) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.data.String()[offset:]
}

// startPlugin starts the plugin with one job, which waits for an enable command.
// There is no job when the configuration is invalid.
func startPlugin(t *testing.T, sys host.System, config string) *plugin {
	t.Helper()
	t.Setenv("NETDATA_DYNCFG_RESTORE", "")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "java.conf"), []byte("jobs:\n  - "+config+"\n"), 0o600))
	h := host.New(sys)
	creator := Creator(h)
	creator.AutoDetectionRetry = 1
	create := creator.CreateV2
	creator.CreateV2 = func() collectorapi.CollectorV2 {
		c := create().(*Collector)
		c.isTerminal = func() bool { return false }
		return c
	}
	p := &plugin{
		t:    t,
		host: h,
		service: &failingService{
			Host: h,
		},
	}
	p.agent = agent.New(agent.Config{
		Name:                "java",
		CollectorsConfigDir: multipath.New(dir),
		ModuleRegistry: collectorapi.Registry{
			"java": creator,
		},
		ProcessFunctions: []funcapi.ProcessFunctionProvider{javafunc.Provider(h)},
		Services:         []composition.ProcessService{p.service},
		RunModePolicy:    policy.Agent(false),
		DiscoveryProviders: []discovery.ProviderFactory{
			discovery.NewProviderFactory("file", func(ctx discovery.BuildContext) (discovery.Discoverer, bool, error) {
				d, err := file.NewDiscovery(file.Config{
					Registry: ctx.Registry,
					Read:     ctx.ReadPaths,
				})
				return d, err == nil, err
			}),
		},
		MinUpdateEvery:          1,
		DisableServiceDiscovery: true,
		DisableVnodes:           true,
	})
	in, writer := io.Pipe()
	p.in = writer
	p.agent.In, p.agent.Out = in, &p.out
	ended := make(chan error, 1)
	p.ended = ended
	go func() {
		err := p.agent.RunContext(context.Background())
		_ = in.Close()
		ended <- err
	}()
	t.Cleanup(p.stop)
	return p
}

// stop ends the plugin as Netdata does. Nothing of the Java code may keep running.
func (p *plugin) stop() {
	if p.ended == nil {
		return
	}
	ended, offset := p.ended, p.mark()
	p.ended = nil
	_, _ = io.WriteString(p.in, "QUIT\n")
	select {
	case err := <-ended:
		require.NoError(p.t, err)
	case <-time.After(10 * time.Second):
		p.t.Fatalf("the plugin did not stop:\n%s", p.out.from(0))
	}
	require.NotContains(p.t, p.out.from(offset), " status failed", "a normal end is no failure")
	require.Eventually(p.t, func() bool { return javaGoroutines() == "" }, 5*time.Second, 5*time.Millisecond,
		"goroutines are left: %s", javaGoroutines())
}

// javaGoroutines returns the goroutines of the host part and the job.
func javaGoroutines() string {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	var left []string
	for _, stack := range strings.Split(string(stacks), "\n\n") {
		if strings.Contains(stack, "java/host.(*") || strings.Contains(stack, "java/collector/java.(*Collector)") {
			left = append(left, stack)
		}
	}
	return strings.Join(left, "\n\n")
}

func (p *plugin) mark() int { return len(p.out.from(0)) }

func (p *plugin) wait(offset int, pattern string) []string {
	p.t.Helper()
	re := regexp.MustCompile(pattern)
	var match []string
	require.Eventually(p.t, func() bool {
		match = re.FindStringSubmatch(p.out.from(offset))
		return match != nil
	}, 10*time.Second, 2*time.Millisecond, "waiting for %s", pattern)
	return match
}

func (p *plugin) call(command, payload string) (status, body string) {
	p.t.Helper()
	p.calls++
	id := fmt.Sprintf("call%d", p.calls)
	var err error
	if payload == "" {
		_, err = fmt.Fprintf(p.in, "FUNCTION %s 5 %q 0xFFFF \"user=test\"\n", id, command)
	} else {
		_, err = fmt.Fprintf(p.in, "FUNCTION_PAYLOAD %s 5 %q 0xFFFF \"user=test\" application/json\n%s\nFUNCTION_PAYLOAD_END\n",
			id, command, payload)
	}
	require.NoError(p.t, err)
	reply := p.wait(0, "(?s)FUNCTION_RESULT_BEGIN "+id+" ([^ ]+) [^\n]*\n(.*?)FUNCTION_RESULT_END")
	return reply[1], strings.TrimSpace(reply[2])
}

// job sends a command for the job and waits for its status, unless it is empty.
func (p *plugin) job(command, payload, status string) {
	p.t.Helper()
	offset := p.mark()
	code, body := p.call("config "+testJobID+" "+command, payload)
	require.Contains(p.t, []string{"200", "202"}, code, body)
	if status != "" {
		p.wait(offset, "CONFIG "+testJobID+" status "+status+"\n")
	}
}

// row returns what the applications Function says about the only JVM.
func (p *plugin) row() (status string, restart bool, detail string) {
	p.t.Helper()
	code, body := p.call("java:applications", "")
	require.Equal(p.t, "200", code, body)
	var table struct {
		Columns map[string]struct {
			Index int `json:"index"`
		} `json:"columns"`
		Data [][]any `json:"data"`
	}
	require.NoError(p.t, json.Unmarshal([]byte(body), &table))
	require.Len(p.t, table.Data, 1)
	row := table.Data[0]
	cell := func(column string) any { return row[table.Columns[column].Index] }
	require.Equal(p.t, testInstance, cell("Instance"))
	return cell("Status").(string), cell("Restart to unload").(bool), cell("Details").(string)
}

func (p *plugin) waitForStatus(status string) {
	p.t.Helper()
	waitForStatus(p.t, p.host, status)
}

func TestFunctionWorksWithoutRunningJob(t *testing.T) {
	const on, off = "live_instrumentation: true", "live_instrumentation: false"
	for name, test := range map[string]struct {
		config string
		loaded bool
		change func(p *plugin)
	}{
		"no job":          {config: "live: true", change: func(*plugin) {}},
		"not yet enabled": {config: on, change: func(*plugin) {}},
		"no opt-in":       {config: off, change: func(p *plugin) { p.job("enable", "", "running") }},
		"disabled":        {config: on, change: func(p *plugin) { p.job("disable", "", "disabled") }},
		"disabled later": {config: on, loaded: true, change: func(p *plugin) {
			p.job("enable", "", "running")
			p.waitForStatus("Waiting for data")
			p.job("disable", "", "disabled")
		}},
		"opt-in removed": {config: on, loaded: true, change: func(p *plugin) {
			p.job("enable", "", "running")
			p.waitForStatus("Waiting for data")
			p.job("update", jobOff, "running")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakehost.New(t)
			p := startPlugin(t, newTestSystem(f), test.config)
			p.wait(0, `FUNCTION GLOBAL "java:applications" `)
			if test.config == on || test.config == off {
				p.wait(0, "CONFIG "+testJobID+" create accepted")
			}
			test.change(p)
			p.waitForStatus("Not monitored")
			status, restart, detail := p.row()
			require.Equal(t, "Not monitored", status)
			require.Equal(t, test.loaded, restart)
			require.Equal(t, "The Java job is off or not running", detail)
			if !test.loaded {
				require.Empty(t, f.Attached())
				require.Equal(t, "127.0.0.1:0", f.Address(), "the receiver was never opened")
			}
			listener, err := f.Listen("tcp4", "127.0.0.1:338")
			require.NoError(t, err, "the port is free")
			require.NoError(t, listener.Close())
		})
	}
}

func TestFailedJobRunsWithoutUserAction(t *testing.T) {
	f := fakehost.New(t)
	f.Load(f.JVM.ID)
	listener, err := f.Listen("tcp4", "127.0.0.1:338")
	require.NoError(t, err)
	p := startPlugin(t, newTestSystem(f), "live_instrumentation: true")
	p.wait(0, "CONFIG "+testJobID+" create accepted")
	p.job("enable", "", "failed")
	p.waitForStatus("Not monitored")
	_, restart, _ := p.row()
	require.True(t, restart)

	offset := p.mark()
	require.NoError(t, listener.Close())
	p.wait(offset, "CONFIG "+testJobID+" status running")
	p.waitForStatus("Waiting for data")
	require.Equal(t, 60, Creator(nil).AutoDetectionRetry)
}

// Every way to end a job, with and without a running load.
func TestEveryEndOfAJob(t *testing.T) {
	const include = `{"live_instrumentation":true,"include":"checkout* *"}`
	for name, change := range map[string]func(p *plugin){
		"edit":    func(p *plugin) { p.job("update", include, "running") },
		"restart": func(p *plugin) { p.job("restart", "", "running") },
		"disable and enable": func(p *plugin) {
			p.job("disable", "", "disabled")
			p.job("enable", "", "running")
		},
		"restart of the job manager": func(p *plugin) {
			offset := p.mark()
			require.NoError(p.t, p.agent.Restart(p.t.Context()))
			p.wait(offset, "CONFIG "+testJobID+" create accepted")
			p.job("enable", "", "running")
		},
		"end of the plugin": nil,
	} {
		for outcome, test := range map[string]struct {
			running bool
			status  string
			loads   int
		}{
			protocol.Attached: {status: "Waiting for data", loads: 1},
			protocol.Blocked:  {status: "Blocked", loads: 2},
			"running":         {running: true, status: "Waiting for data", loads: 1},
			"refused later":   {running: true, status: "Blocked", loads: 2},
		} {
			t.Run(name+"/"+outcome, func(t *testing.T) {
				f := fakehost.New(t)
				if test.status == "Blocked" {
					f.Outcome = protocol.Blocked
				}
				sys := newTestSystem(f)
				var loads atomic.Int32
				loading := make(chan struct{})
				sys.Attach = func(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
					first := loads.Add(1) == 1
					// The helper marks the JVM before it answers.
					result := f.Attach(ctx, req)
					if first && test.running {
						close(loading)
						<-ctx.Done()
						return protocol.AttachResult{
							Status: protocol.Unknown,
						}
					}
					return result
				}
				p := startPlugin(t, sys, "live_instrumentation: true")
				p.wait(0, "CONFIG "+testJobID+" create accepted")
				p.job("enable", "", "running")
				if test.running {
					<-loading
					p.waitForStatus("Attaching")
				} else {
					p.waitForStatus(test.status)
				}
				if change == nil {
					p.stop()
					require.EqualValues(t, 1, loads.Load())
					return
				}
				change(p)
				p.waitForStatus(test.status)
				p.stop()
				require.EqualValues(t, test.loads, loads.Load())
			})
		}
	}
}

func TestReceiverFailureDoesNotEndTheJob(t *testing.T) {
	f := fakehost.New(t)
	sys := newTestSystem(f)
	sys.Interval = 50 * time.Millisecond
	p := startPlugin(t, sys, "live_instrumentation: true")
	p.wait(0, "CONFIG "+testJobID+" create accepted")
	p.job("enable", "", "running")
	p.waitForStatus("Waiting for data")
	offset := p.mark()
	f.FailReceiver()
	export := readExport(t)
	client := http.Client{
		Timeout: 3 * time.Second,
	}
	defer client.CloseIdleConnections()
	// Like a JVM, repeat the export. One that waits too long for its collection is dropped.
	require.Eventually(t, func() bool {
		fakehost.StampExport(export, time.Now())
		reply, err := client.Do(
			fakehost.NewExportRequest(t, f.Address(), testInstance, fakehost.EncodeExport(t, export)),
		)
		if err != nil || reply.Body.Close() != nil || reply.StatusCode != http.StatusOK {
			return false
		}
		return strings.Contains(p.out.from(offset), "CHART 'java.")
	}, 10*time.Second, 200*time.Millisecond)
	p.waitForStatus("Collecting")
	require.NotContains(t, p.out.from(offset), "CONFIG "+testJobID, "the job keeps its status")
	require.Len(t, f.Attached(), 1)
}

func TestDeadHostPartFailsTheJob(t *testing.T) {
	f := fakehost.New(t)
	sys := newTestSystem(f)
	sys.Interval = 20 * time.Millisecond
	p := startPlugin(t, sys, "live_instrumentation: true")
	p.wait(0, "CONFIG "+testJobID+" create accepted")
	p.job("enable", "", "running")
	p.waitForStatus("Waiting for data")
	offset := p.mark()
	p.service.ctx.broken.Store(true)
	p.wait(offset, "CONFIG "+testJobID+" status failed")
	listener, err := f.Listen("tcp4", "127.0.0.1:338")
	require.NoError(t, err, "the port is free")
	require.NoError(t, listener.Close())
	code, reason := p.call("java:applications", "")
	require.Equal(t, "503", code)
	require.Contains(t, reason, host.ErrStopped.Error())

	code, reason = p.call("config "+testJobID+" restart", "")
	require.Equal(t, "422", code)
	require.Contains(t, reason, host.ErrStopped.Error())
	offset = p.mark()
	time.Sleep(1500 * time.Millisecond)
	require.NotContains(t, p.out.from(offset), "CONFIG "+testJobID, "no retry can succeed")
}

// Everything but a running job leaves the host part alone.
func TestConfigurationCommandsHaveNoSideEffects(t *testing.T) {
	f := fakehost.New(t)
	sys := newTestSystem(f)
	var opened atomic.Int32
	sys.Listen = func(network, address string) (net.Listener, error) {
		opened.Add(1)
		return f.Listen(network, address)
	}
	p := startPlugin(t, sys, "live_instrumentation: false")
	p.wait(0, "CONFIG "+testJobID+" create accepted")
	commands := func() {
		t.Helper()
		for command, payload := range map[string]string{"schema": "", "get": "", "test java": jobOn, "userconfig java": jobOn} {
			code, body := p.call("config "+testJobID+" "+command, payload)
			require.Equal(t, "200", code, "%s: %s", command, body)
		}
	}
	commands()
	p.job("enable", "", "running")
	commands()
	p.waitForStatus("Not monitored")
	require.Zero(t, opened.Load())
	require.Empty(t, f.Attached())

	p.job("update", jobOn, "running")
	p.waitForStatus("Waiting for data")
	commands()
	p.waitForStatus("Waiting for data")
	require.EqualValues(t, 1, opened.Load())
	require.Len(t, f.Attached(), 1)
}
