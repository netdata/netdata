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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/multipath"
	"github.com/netdata/netdata/go/plugins/plugin/agent"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/file"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/agent/policy"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/jvmsd"
)

const testTemplateID = "java:collector:java"

const (
	// otherJAR belongs to the second JVM of the tests with two applications.
	otherJAR         = "orders.jar"
	otherApplication = "orders"
	otherPID         = fakeproc.PID + 1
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
	calls   atomic.Int32
	// parallel is set when other tests run plugins, too.
	parallel bool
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

// startPlugin starts the plugin with jobs from a file and without discovery. The
// jobs wait for an enable command.
func startPlugin(t *testing.T, sys host.System, jobs ...Config) *plugin {
	t.Helper()
	p := newPlugin(t, sys, "", jobs)
	p.start(jobs)
	return p
}

// newPlugin prepares the plugin with a rule for the discovery and jobs from files.
func newPlugin(t *testing.T, sys host.System, rule string, jobs []Config) *plugin {
	t.Helper()
	// Jobs in a file of the user stay when they fail.
	dir := filepath.Join(t.TempDir(), "etc")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sd"), 0o700))
	data, err := yaml.Marshal(map[string]any{"jobs": jobs})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "java.conf"), data, 0o600))
	if rule != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sd/jvm.conf"), []byte(rule), 0o600))
	}
	apps := jvmsd.NewApplications(sys.Now)
	h := host.New(sys, apps)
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
			discovery.NewProviderFactory("sd", func(ctx discovery.BuildContext) (discovery.Discoverer, bool, error) {
				d, err := sd.NewServiceDiscovery(sd.Config{
					Epoch:          ctx.Epoch,
					Attempts:       ctx.Attempts,
					ConfigDefaults: ctx.Registry,
					PluginName:     ctx.Identity.Name,
					RunModePolicy:  ctx.RunMode,
					DyncfgOutput:   ctx.DyncfgOutput,
					ConfDir:        ctx.Paths.ServiceDiscoveryConfigDir,
					FnReg:          ctx.FnReg,
					Discoverers:    jvmsd.Registry(apps, h.List),
				})
				return d, err == nil && rule != "", err
			}),
		},
		ServiceDiscoveryConfigDir: multipath.New(filepath.Join(dir, "sd")),
		MinUpdateEvery:            1,
		DisableVnodes:             true,
	})
	return p
}

// start runs the plugin until the test ends or calls stop.
func (p *plugin) start(jobs []Config) {
	p.t.Helper()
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
	p.t.Cleanup(p.stop)
	for _, job := range jobs {
		p.wait(0, regexp.QuoteMeta("CONFIG "+jobID(job)+" create accepted job "))
	}
}

func jobID(job Config) string { return testTemplateID + ":" + job.Name }

// payload returns the job as the dashboard sends it.
func payload(t *testing.T, job Config) string {
	t.Helper()
	data, err := yaml.Marshal(job)
	require.NoError(t, err)
	var options map[string]any
	require.NoError(t, yaml.Unmarshal(data, &options))
	delete(options, "name")
	data, err = json.Marshal(options)
	require.NoError(t, err)
	return string(data)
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
	case <-time.After(waitLimit):
		p.t.Fatalf("the plugin did not stop:\n%s", p.out.from(0))
	}
	require.NotRegexp(p.t, "CONFIG "+testTemplateID+`:\S+ status failed`, p.out.from(offset), "a normal end is no failure")
	if p.parallel {
		return
	}
	require.Eventually(p.t, func() bool { return javaGoroutines() == "" }, waitLimit, 5*time.Millisecond,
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
	}, waitLimit, 2*time.Millisecond, "waiting for %s", pattern)
	return match
}

func (p *plugin) call(command, payload string) (status, body string) {
	p.t.Helper()
	n := p.calls.Add(1)
	id := fmt.Sprintf("call%d", n)
	// The address of a user can change with every call, for example behind a proxy.
	source := fmt.Sprintf("user=test,ip=192.0.2.%d", n%256)
	offset := p.mark()
	var err error
	if payload == "" {
		_, err = fmt.Fprintf(p.in, "FUNCTION %s 5 %q 0xFFFF %q\n", id, command, source)
	} else {
		_, err = fmt.Fprintf(p.in, "FUNCTION_PAYLOAD %s 5 %q 0xFFFF %q application/json\n%s\nFUNCTION_PAYLOAD_END\n",
			id, command, source, payload)
	}
	require.NoError(p.t, err)
	reply := p.wait(offset, "(?s)FUNCTION_RESULT_BEGIN "+id+" ([^ ]+) [^\n]*\n(.*?)FUNCTION_RESULT_END")
	return reply[1], strings.TrimSpace(reply[2])
}

// job sends a command for a job and waits for its status, unless that is empty.
func (p *plugin) job(job Config, command, status string) {
	p.t.Helper()
	offset := p.mark()
	var options string
	if command == "update" {
		options = payload(p.t, job)
	}
	code, body := p.call("config "+jobID(job)+" "+command, options)
	require.Contains(p.t, []string{"200", "202"}, code, body)
	if status != "" {
		p.waitForJob(offset, job, status)
	}
}

func (p *plugin) waitForJob(offset int, job Config, status string) {
	p.t.Helper()
	p.wait(offset, regexp.QuoteMeta("CONFIG "+jobID(job)+" status "+status+"\n"))
}

// create adds a job as the dashboard does.
func (p *plugin) create(job Config) {
	p.t.Helper()
	p.wait(0, "CONFIG "+testTemplateID+" create accepted template ")
	code, body := p.call("config "+testTemplateID+" add "+job.Name, payload(p.t, job))
	require.Equal(p.t, "202", code, body)
}

// jvmRow is what the applications Function says about a JVM.
type jvmRow struct {
	status string
	detail string
}

// row returns the only JVM of an application.
func (p *plugin) row(application string) jvmRow {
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
	var found []jvmRow
	for _, row := range table.Data {
		cell := func(column string) any { return row[table.Columns[column].Index] }
		if cell("Application") == application {
			found = append(found, jvmRow{
				status: cell("Status").(string),
				detail: cell("Details").(string),
			})
		}
	}
	require.Len(p.t, found, 1)
	return found[0]
}

func (p *plugin) waitForStatus(application, status string) {
	p.t.Helper()
	waitForStatus(p.t, p.host, application, status)
}

// waitForJVMs waits until the chart of a job shows one JVM, which is in this state.
func (p *plugin) waitForJVMs(offset int, job Config, state string) {
	p.t.Helper()
	p.wait(offset, "BEGIN '"+regexp.QuoteMeta("java_"+job.Name+".java_application_jvms_"+job.Application)+
		"'\n(SET '[^']+' = 0\n)*SET '"+state+"' = 1\n(SET '[^']+' = 0\n)*END ")
}

// send delivers a new export of a JVM and returns the answer of the receiver.
func send(t *testing.T, f *fakehost.Host, pid int) int {
	t.Helper()
	export := readExport(t)
	fakehost.StampExport(export, time.Now())
	id := procfs.ID{
		PID:       pid,
		StartTime: f.JVM.StartTime,
	}
	req := fakehost.NewExportRequest(t, f.Address(), id.String(), fakehost.EncodeExport(t, export))
	// A changed job can restart the receiver, which ends the connections that the client keeps.
	req.Close = true
	reply, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, reply.Body.Close())
	return reply.StatusCode
}

// addOther adds the JVM of the second application.
func addOther(f *fakehost.Host) { f.Proc.Add(fakeproc.JVM(otherPID, fakehost.Account, otherJAR)) }

// requireFreePort waits for the receiver to close. The table can show the end of the monitoring earlier.
func requireFreePort(t *testing.T, f *fakehost.Host) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		listener, err := f.Listen("tcp4", "127.0.0.1:338")
		require.NoError(c, err, "the port is free")
		require.NoError(c, listener.Close())
	}, waitLimit, 5*time.Millisecond)
}

func TestFunctionWorksWithoutLoadingJob(t *testing.T) {
	const noJob = "No running job"
	never, runtime := newConfig(fakehost.JAR, host.LoadNever), newConfig(fakehost.JAR, host.LoadRuntime)
	tests := map[string]struct {
		jobs       []Config
		change     func(p *plugin)
		loaded     bool
		wantDetail string
	}{
		"no job":          {change: func(*plugin) {}, wantDetail: noJob},
		"not yet enabled": {jobs: []Config{runtime}, change: func(*plugin) {}, wantDetail: noJob},
		"never": {
			jobs:       []Config{never},
			change:     func(p *plugin) { p.job(never, "enable", "running") },
			wantDetail: "load: never",
		},
		"disabled": {
			jobs:       []Config{runtime},
			change:     func(p *plugin) { p.job(runtime, "disable", "disabled") },
			wantDetail: noJob,
		},
		"disabled later": {
			jobs: []Config{runtime},
			change: func(p *plugin) {
				p.job(runtime, "enable", "running")
				p.waitForStatus(testApplication, "Waiting for data")
				p.job(runtime, "disable", "disabled")
			},
			loaded:     true,
			wantDetail: noJob,
		},
		"removed": {
			change: func(p *plugin) {
				p.create(runtime)
				p.job(runtime, "enable", "running")
				p.waitForStatus(testApplication, "Waiting for data")
				p.job(runtime, "remove", "")
				p.wait(0, regexp.QuoteMeta("CONFIG "+jobID(runtime)+" delete"))
			},
			loaded:     true,
			wantDetail: noJob,
		},
		"edited to never": {
			jobs: []Config{runtime},
			change: func(p *plugin) {
				p.job(runtime, "enable", "running")
				p.waitForStatus(testApplication, "Waiting for data")
				p.job(never, "update", "running")
			},
			loaded:     true,
			wantDetail: "load: never",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f := fakehost.New(t)
			p := startPlugin(t, newTestSystem(f), test.jobs...)
			p.wait(0, `FUNCTION GLOBAL "java:applications" `)
			test.change(p)
			p.waitForStatus(testApplication, "Not monitored")
			row := p.row(testApplication)
			require.Contains(t, row.detail, test.wantDetail)
			if test.loaded {
				require.Len(t, f.Attached(), 1)
			} else {
				require.Empty(t, f.Attached())
				require.Equal(t, "127.0.0.1:0", f.Address(), "the receiver was never opened")
			}
			requireFreePort(t, f)
		})
	}
}

// A wrong job is refused on every way into the plugin, with the reason.
func TestWrongJobIsRefused(t *testing.T) {
	good := newConfig(fakehost.JAR, host.LoadRuntime)
	wrong := func(change func(c *Config)) Config {
		c := good
		change(&c)
		return c
	}
	tests := map[string]struct {
		job     Config
		wantErr string
	}{
		"name":           {job: wrong(func(c *Config) { c.Service = "shop" }), wantErr: `must be \"checkout@shop\"`},
		"no application": {job: wrong(func(c *Config) { c.Application = "" }), wantErr: "application is required"},
		"no owner":       {job: wrong(func(c *Config) { c.Service = "" }), wantErr: "service is required"},
		"two owners":     {job: wrong(func(c *Config) { c.Account = "alice" }), wantErr: "either service or account"},
		"load":           {job: wrong(func(c *Config) { c.Load = "restart" }), wantErr: "load must be"},
		"interval":       {job: wrong(func(c *Config) { c.UpdateEvery = 10 }), wantErr: "update_every must be 1"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			refused := func(p *plugin, command string) {
				t.Helper()
				code, body := p.call("config "+command, payload(t, test.job))
				assert.NotContains(t, []string{"200", "202"}, code, command)
				assert.Contains(t, body, test.wantErr, command)
			}

			f := fakehost.New(t)
			p := startPlugin(t, newTestSystem(f), good)
			refused(p, testTemplateID+" test "+test.job.Name)
			refused(p, jobID(good)+" test")
			p.job(good, "enable", "running")
			p.waitForStatus(testApplication, "Waiting for data")
			offset := p.mark()
			refused(p, jobID(good)+" update")
			require.NotContains(t, p.out.from(offset), "status failed")
			require.Equal(t, "Waiting for data", p.row(testApplication).status, "the job continues")

			p.stop()

			// The job manager accepts any new job. It fails, and a restart tells why.
			f = fakehost.New(t)
			p = startPlugin(t, newTestSystem(f), test.job)
			p.job(test.job, "enable", "failed")
			refused(p, jobID(test.job)+" restart")
			p.stop()
			p = startPlugin(t, newTestSystem(f))
			p.create(test.job)
			p.job(test.job, "enable", "failed")
			refused(p, jobID(test.job)+" restart")
			require.Empty(t, f.Attached())
		})
	}
}

// One job waits for a port that another program holds.
func TestFailedJobRunsWithoutUserAction(t *testing.T) {
	f := fakehost.New(t)
	f.Load(f.JVM.ID)
	addOther(f)
	listener, err := f.Listen("tcp4", "127.0.0.1:338")
	require.NoError(t, err)
	loading, never := newConfig(fakehost.JAR, host.LoadRuntime), newConfig(otherJAR, host.LoadNever)
	p := startPlugin(t, newTestSystem(f), loading, never)
	p.job(loading, "enable", "failed")
	p.waitForStatus(testApplication, "Not monitored")
	require.Contains(t, p.row(testApplication).detail, "The job "+loading.Name+" has not started: ")
	p.job(never, "enable", "running")
	p.waitForStatus(otherApplication, "Not monitored")

	offset := p.mark()
	require.NoError(t, listener.Close())
	p.waitForJob(offset, loading, "running")
	p.waitForStatus(testApplication, "Waiting for data")
	require.NotContains(t, p.out.from(offset), "CONFIG "+jobID(never))
	require.Equal(t, 60, Creator(nil).AutoDetectionRetry)
}

// Every way to end a job, with and without a running load. Another job collects
// all the time.
func TestEveryEndOfAJob(t *testing.T) {
	job, other := newConfig(fakehost.JAR, host.LoadRuntime), newConfig(otherJAR, host.LoadRuntime)
	never := newConfig(fakehost.JAR, host.LoadNever)
	for name, change := range map[string]func(p *plugin){
		"edit": func(p *plugin) {
			p.job(never, "update", "running")
			p.waitForStatus(testApplication, "Not monitored")
			p.job(job, "update", "running")
		},
		"restart": func(p *plugin) { p.job(job, "restart", "running") },
		"disable and enable": func(p *plugin) {
			p.job(job, "disable", "disabled")
			p.job(job, "enable", "running")
		},
		"remove and add": func(p *plugin) {
			p.job(job, "remove", "")
			p.create(job)
			p.job(job, "enable", "running")
		},
		"restart of the job manager": func(p *plugin) {
			offset := p.mark()
			require.NoError(p.t, p.agent.Restart(p.t.Context()))
			p.wait(offset, regexp.QuoteMeta("CONFIG "+jobID(other)+" create accepted job "))
			p.job(other, "enable", "running")
			p.create(job)
			p.job(job, "enable", "running")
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
				addOther(f)
				sys := newTestSystem(f)
				var loads, otherLoads atomic.Int32
				loading := make(chan struct{})
				sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
					if req.JAR == otherJAR {
						otherLoads.Add(1)
						return f.Attach(ctx, req)
					}
					first := loads.Add(1) == 1
					// The helper marks the JVM before it answers.
					result := protocol.Result{
						Status: protocol.Blocked,
					}
					if test.status != protocol.Blocked {
						result = f.Attach(ctx, req)
					}
					if first && test.running {
						close(loading)
						<-ctx.Done()
						return protocol.Result{
							Status: protocol.Unknown,
						}
					}
					return result
				}
				p := startPlugin(t, sys, other)
				p.job(other, "enable", "running")
				p.waitForStatus(otherApplication, "Waiting for data")
				require.Equal(t, http.StatusOK, send(t, f, otherPID))
				p.create(job)
				p.job(job, "enable", "running")
				if test.running {
					<-loading
					p.waitForStatus(testApplication, "Attaching")
				} else {
					p.waitForStatus(testApplication, test.status)
				}
				if change == nil {
					p.stop()
					require.EqualValues(t, 1, loads.Load())
					return
				}
				change(p)
				p.waitForStatus(testApplication, test.status)
				require.Equal(t, http.StatusOK, send(t, f, otherPID))
				p.waitForStatus(otherApplication, "Collecting")
				p.stop()
				require.EqualValues(t, test.loads, loads.Load())
				require.EqualValues(t, 1, otherLoads.Load())
			})
		}
	}
}

// One job has a running load and a waiting JVM while the other one comes and goes.
func TestOtherJobsLeaveARunningLoadAlone(t *testing.T) {
	job, other := newConfig(fakehost.JAR, host.LoadRuntime), newConfig(otherJAR, host.LoadRuntime)
	f := fakehost.New(t)
	addOther(f)
	sys := newTestSystem(f)
	loading, finish := make(chan struct{}), make(chan struct{})
	sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
		result := f.Attach(ctx, req)
		if req.JAR == fakehost.JAR {
			close(loading)
			select {
			case <-finish:
			case <-ctx.Done():
				result.Status = protocol.Unknown
			}
		}
		return result
	}
	p := startPlugin(t, sys, job, other)
	p.job(job, "enable", "running")
	<-loading
	p.job(other, "enable", "running")
	p.waitForStatus(otherApplication, "Queued")
	p.job(newConfig(otherJAR, host.LoadNever), "update", "running")
	p.waitForStatus(otherApplication, "Not monitored")
	p.job(other, "update", "running")
	p.job(other, "restart", "running")
	p.job(other, "disable", "disabled")
	require.Equal(t, "Attaching", p.row(testApplication).status)
	p.job(other, "enable", "running")
	close(finish)
	p.waitForStatus(testApplication, "Waiting for data")
	p.waitForStatus(otherApplication, "Waiting for data")
	require.Len(t, f.Attached(), 2)
}

func TestChangeOfLoad(t *testing.T) {
	runtime, never := newConfig(fakehost.JAR, host.LoadRuntime), newConfig(fakehost.JAR, host.LoadNever)
	other := newConfig(otherJAR, host.LoadRuntime)
	f := fakehost.New(t)
	addOther(f)
	p := startPlugin(t, newTestSystem(f), never, other)
	p.job(other, "enable", "running")
	p.job(never, "enable", "running")
	p.waitForStatus(testApplication, "Not monitored")
	p.waitForStatus(otherApplication, "Waiting for data")
	require.Equal(t, http.StatusOK, send(t, f, otherPID))
	require.Equal(t, http.StatusForbidden, send(t, f, f.JVM.PID))
	require.Len(t, f.Attached(), 1)

	offset := p.mark()
	p.job(runtime, "update", "running")
	p.waitForStatus(testApplication, "Waiting for data")
	p.waitForJVMs(offset, runtime, "no data")
	offset = p.mark()
	require.Equal(t, http.StatusOK, send(t, f, f.JVM.PID))
	p.waitForStatus(testApplication, "Collecting")
	p.waitForJVMs(offset, runtime, "collecting")

	offset = p.mark()
	p.job(never, "update", "running")
	require.Equal(t, http.StatusForbidden, send(t, f, f.JVM.PID))
	require.Equal(t, http.StatusOK, send(t, f, otherPID))
	p.waitForStatus(testApplication, "Not monitored")
	p.wait(offset, `CHART 'java_checkout@checkout\.[^\n]*obsolete`)

	p.job(runtime, "update", "running")
	p.waitForStatus(testApplication, "Waiting for data")
	require.Equal(t, http.StatusOK, send(t, f, f.JVM.PID))
	p.waitForStatus(testApplication, "Collecting")
	require.Len(t, f.Attached(), 2, "the agent is loaded once")
}

// The user adds the launch option and restarts the application.
func TestStartup(t *testing.T) {
	never, startup := newConfig(fakehost.JAR, host.LoadNever), newConfig(fakehost.JAR, host.LoadStartup)
	runtime := newConfig(fakehost.JAR, host.LoadRuntime)
	f := fakehost.New(t)
	sys := newTestSystem(f)
	p := startPlugin(t, sys, startup)
	p.job(startup, "enable", "running")
	p.waitForStatus(testApplication, "Launch option missing")
	p.waitForJVMs(0, startup, "not loaded")
	row := p.row(testApplication)
	require.Contains(t, row.detail, "EnvironmentFile=-/usr/share/netdata/java/start.env")

	offset := p.mark()
	f.Proc.Remove(f.JVM.PID)
	started := fakeproc.JVM(fakeproc.PID+2, fakehost.Account, fakehost.JAR)
	// The thread comes first, because a list can contain the JVM as soon as it exists.
	f.Proc.StartAgent(started.PID)
	f.Proc.Add(started)
	require.Equal(t, http.StatusOK, send(t, f, started.PID))
	p.waitForStatus(testApplication, "Collecting")
	p.waitForJVMs(offset, startup, "collecting")

	for _, job := range []Config{runtime, startup} {
		p.job(job, "update", "running")
		p.waitForStatus(testApplication, "Waiting for data")
		require.Equal(t, http.StatusOK, send(t, f, started.PID))
		p.waitForStatus(testApplication, "Collecting")
	}
	p.job(never, "update", "running")
	p.waitForStatus(testApplication, "Not monitored")
	require.Contains(t, p.row(testApplication).detail, "stays until the application restarts")
	requireFreePort(t, f)
	require.Empty(t, f.Attached(), "nothing is loaded into a JVM that has the agent")
	require.Len(t, f.Checked(), 1)
}

func TestReceiverFailureDoesNotEndTheJobs(t *testing.T) {
	jobs := []Config{newConfig(fakehost.JAR, host.LoadRuntime), newConfig(otherJAR, host.LoadRuntime)}
	f := fakehost.New(t)
	addOther(f)
	sys := newTestSystem(f)
	sys.Interval = 50 * time.Millisecond
	p := startPlugin(t, sys, jobs...)
	for _, job := range jobs {
		p.job(job, "enable", "running")
		p.waitForStatus(job.Application, "Waiting for data")
	}
	offset := p.mark()
	f.FailReceiver()
	client := http.Client{
		Timeout: 3 * time.Second,
	}
	defer client.CloseIdleConnections()
	for i, job := range jobs {
		export := readExport(t)
		id := procfs.ID{
			PID:       fakeproc.PID + i,
			StartTime: f.JVM.StartTime,
		}
		// Like a JVM, repeat the export. One that waits too long for its collection is dropped.
		require.Eventually(t, func() bool {
			fakehost.StampExport(export, time.Now())
			reply, err := client.Do(
				fakehost.NewExportRequest(t, f.Address(), id.String(), fakehost.EncodeExport(t, export)),
			)
			if err != nil || reply.Body.Close() != nil || reply.StatusCode != http.StatusOK {
				return false
			}
			return strings.Contains(p.out.from(offset), "CHART 'java_"+job.Name+".java_pool_connections_")
		}, waitLimit, 200*time.Millisecond)
		p.waitForStatus(job.Application, "Collecting")
	}
	require.NotContains(t, p.out.from(offset), "CONFIG "+testTemplateID, "the jobs keep their status")
	require.Len(t, f.Attached(), 2)
}

func TestDeadHostPartFailsTheJobs(t *testing.T) {
	jobs := []Config{newConfig(fakehost.JAR, host.LoadRuntime), newConfig(otherJAR, host.LoadNever)}
	f := fakehost.New(t)
	addOther(f)
	sys := newTestSystem(f)
	sys.Interval = 20 * time.Millisecond
	p := startPlugin(t, sys, jobs...)
	for _, job := range jobs {
		p.job(job, "enable", "running")
	}
	p.waitForStatus(testApplication, "Waiting for data")
	offset := p.mark()
	p.service.ctx.broken.Store(true)
	for _, job := range jobs {
		p.waitForJob(offset, job, "failed")
	}
	requireFreePort(t, f)
	code, reason := p.call("java:applications", "")
	require.Equal(t, "503", code)
	require.Contains(t, reason, host.ErrStopped.Error())

	for _, job := range jobs {
		offset = p.mark()
		code, reason = p.call("config "+jobID(job)+" restart", "")
		require.Equal(t, "422", code)
		require.Contains(t, reason, host.ErrStopped.Error())
		p.waitForJob(offset, job, "failed")
	}
	offset = p.mark()
	time.Sleep(1500 * time.Millisecond)
	require.NotContains(t, p.out.from(offset), "CONFIG "+testTemplateID, "no retry can succeed")
}

// Only a running job loads the agent and keeps the port open. A test opens the port for a
// moment, because the job would fail without it.
func TestConfigurationCommandsHaveNoSideEffects(t *testing.T) {
	never, runtime := newConfig(fakehost.JAR, host.LoadNever), newConfig(fakehost.JAR, host.LoadRuntime)
	startup := newConfig(fakehost.JAR, host.LoadStartup)
	f := fakehost.New(t)
	sys := newTestSystem(f)
	var opened atomic.Int32
	sys.Listen = func(network, address string) (net.Listener, error) {
		opened.Add(1)
		return f.Listen(network, address)
	}
	p := startPlugin(t, sys, never)
	commands := func() {
		t.Helper()
		for _, job := range []Config{runtime, startup} {
			options := payload(t, job)
			for command, payload := range map[string]string{
				testTemplateID + " schema":                 "",
				testTemplateID + " test " + job.Name:       options,
				testTemplateID + " userconfig " + job.Name: options,
				jobID(job) + " get":                        "",
				jobID(job) + " test":                       options,
				jobID(job) + " userconfig":                 options,
			} {
				code, body := p.call("config "+command, payload)
				require.Equal(t, "200", code, "%s: %s", command, body)
			}
		}
	}
	commands()
	p.job(never, "enable", "running")
	commands()
	p.waitForStatus(testApplication, "Not monitored")
	requireFreePort(t, f)
	require.Empty(t, f.Attached())

	p.job(runtime, "update", "running")
	p.waitForStatus(testApplication, "Waiting for data")
	before := opened.Load()
	checked := len(f.Checked())
	commands()
	p.waitForStatus(testApplication, "Waiting for data")
	require.Equal(t, before, opened.Load())
	for _, req := range f.Checked()[checked:] {
		require.False(t, req.Running, "the JVM has the agent, only its next start matters")
	}
	require.Len(t, f.Attached(), 1)
}

// What the dashboard shows and saves again is the job as it was.
func TestConfigurationRoundTrips(t *testing.T) {
	job := Config{
		Name:        "shop_orders@shop_x2dapi",
		Application: "shop.orders",
		Service:     `shop\x2dapi`,
		Load:        "runtime",
	}
	p := startPlugin(t, newTestSystem(fakehost.New(t)))
	p.create(job)
	p.job(job, "enable", "running")
	code, form := p.call("config "+jobID(job)+" get", "")
	require.Equal(t, "200", code, form)
	require.JSONEq(t, `{"application":"shop.orders","service":"shop\\x2dapi","load":"runtime"}`, form)
	code, body := p.call("config "+jobID(job)+" update", form)
	require.Contains(t, []string{"200", "202"}, code, body)
}

// The preview only converts the form to a file. Its name always comes from the request.
func TestConfigurationPreview(t *testing.T) {
	job := newConfig(fakehost.JAR, host.LoadRuntime)
	p := startPlugin(t, newTestSystem(fakehost.New(t)), job)
	for options, want := range map[string]Config{
		payload(t, job): job,
		`{"application":"shop.orders","service":"shop\\x2dapi"}`: {
			Name:        job.Name,
			Application: "shop.orders",
			Service:     `shop\x2dapi`,
			Load:        "never",
		},
		`{"name":"check","application":"checkout"}`: {
			Name:        job.Name,
			Application: "checkout",
			Load:        "never",
		},
	} {
		for _, command := range []string{testTemplateID + " userconfig " + job.Name, jobID(job) + " userconfig"} {
			code, preview := p.call("config "+command, options)
			require.Equal(t, "200", code, preview)
			var file struct {
				Jobs []Config `yaml:"jobs"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(preview), &file))
			require.Equal(t, []Config{want}, file.Jobs)
		}
	}
}
