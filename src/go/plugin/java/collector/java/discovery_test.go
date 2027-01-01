// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// These tests run the plugin with its real service discovery, job manager and
// stock rule. A change takes up to four seconds to reach a job, so the tests run at
// the same time. To see that a job has not changed, they wait for the job of an
// application that starts together with the change.

const (
	pipelineTemplateID = "java:sd:jvm"
	pipelineID         = pipelineTemplateID + ":jvm"
)

// discoveringPlugin is a plugin whose Agent enables every new job, as Netdata does.
type discoveringPlugin struct {
	*plugin
	f *fakehost.Host
	// skipped is what the clock is ahead.
	skipped atomic.Int64
	nextPID int
}

// startDiscovery starts the plugin on a host whose JVMs have run for an hour.
func startDiscovery(t *testing.T, f *fakehost.Host, rule string, jobs ...Config) *discoveringPlugin {
	t.Helper()
	d := &discoveringPlugin{
		f:       f,
		nextPID: otherPID,
	}
	f.Proc.SetAge(time.Hour)
	sys := newTestSystem(f)
	sys.Interval = 20 * time.Millisecond
	sys.Now = func() time.Time { return time.Now().Add(time.Duration(d.skipped.Load())) }
	d.plugin = newPlugin(t, sys, rule, jobs)
	d.parallel = true
	d.start(jobs)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.enableNewJobs(done) }()
	t.Cleanup(func() { close(done); <-stopped })
	return d
}

// enableNewJobs answers like the Agent, which remembers what the user has disabled.
func (d *discoveringPlugin) enableNewJobs(done <-chan struct{}) {
	created := regexp.MustCompile(`(?m)^CONFIG (\S+) (create accepted job|status disabled|status running) ?.*\n`)
	disabled := make(map[string]bool)
	for offset := 0; ; {
		select {
		case <-done:
			return
		case <-time.After(2 * time.Millisecond):
		}
		text := d.out.from(offset)
		for _, match := range created.FindAllStringSubmatchIndex(text, -1) {
			id, event := text[match[2]:match[3]], text[match[4]:match[5]]
			switch event {
			case "status disabled":
				disabled[id] = true
			case "status running":
				delete(disabled, id)
			default:
				command := "enable"
				if disabled[id] {
					command = "disable"
				}
				_, _ = fmt.Fprintf(d.in, "FUNCTION agent%d 5 %q 0xFFFF \"user=agent\"\n",
					d.calls.Add(1), "config "+id+" "+command)
			}
		}
		if end := strings.LastIndexByte(text, '\n'); end >= 0 {
			offset += end + 1
		}
	}
}

// add starts a JVM of this age and returns it.
func (d *discoveringPlugin) add(jar string, age time.Duration) jvm.Process {
	d.t.Helper()
	p := fakeproc.JVM(d.nextPID, fakehost.Account, jar)
	d.nextPID++
	d.addJVM(p, age)
	return p
}

func (d *discoveringPlugin) addJVM(p jvm.Process, age time.Duration) {
	d.t.Helper()
	p.StartTime += uint64((time.Hour - age) / (10 * time.Millisecond))
	d.f.Proc.Add(p)
}

// remove ends a JVM and returns after a list without it.
func (d *discoveringPlugin) remove(pid int) {
	d.t.Helper()
	d.f.Proc.Remove(pid)
	require.Eventually(d.t, func() bool {
		rows, err := d.host.Applications()
		if err != nil {
			return false
		}
		for _, row := range rows {
			if row.PID == pid {
				return false
			}
		}
		return true
	}, waitLimit, time.Millisecond)
}

func (d *discoveringPlugin) advance(by time.Duration) { d.skipped.Add(int64(by)) }

// passes waits until a new application has its job. By then, everything that has
// happened before has reached the jobs.
func (d *discoveringPlugin) passes() {
	d.t.Helper()
	d.waitForNewJob(d.add(fmt.Sprintf("later%d.jar", d.nextPID), time.Hour).Application)
}

func (d *discoveringPlugin) waitForNewJob(app jvm.Application) {
	d.t.Helper()
	d.wait(0, regexp.QuoteMeta("CONFIG "+testTemplateID+":"+app.JobName()+" status running\n"))
}

// jobs returns the status of every job that the dashboard shows.
func (d *discoveringPlugin) jobs() map[string]string {
	line := regexp.MustCompile(`(?m)^CONFIG ` + testTemplateID + `:(\S+) (create (\S+) job|status (\S+)|delete)`)
	jobs := make(map[string]string)
	for _, match := range line.FindAllStringSubmatch(d.out.from(0), -1) {
		if match[2] == "delete" {
			delete(jobs, match[1])
			continue
		}
		jobs[match[1]] = match[3] + match[4]
	}
	return jobs
}

func (d *discoveringPlugin) waitForJobs(want map[string]string) {
	d.t.Helper()
	require.Eventually(d.t, func() bool { return maps.Equal(d.jobs(), want) }, waitLimit, 50*time.Millisecond,
		"waiting for %v", want)
}

// requireUntouched requires that the job has not changed since the offset.
func (d *discoveringPlugin) requireUntouched(offset int, job string) {
	d.t.Helper()
	since := d.out.from(offset)
	require.NotContains(d.t, since, "CONFIG "+testTemplateID+":"+job+" ")
	require.NotRegexp(d.t, `CHART 'java_`+regexp.QuoteMeta(job)+`\.[^\n]*obsolete`, since)
}

// requireStaysDisabled waits for a job that returns, and for the Agent's answer.
func (d *discoveringPlugin) requireStaysDisabled(offset int, job string) {
	d.t.Helper()
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":"+job+" status disabled"))
	require.NotContains(d.t, d.out.from(offset), "CONFIG "+testTemplateID+":"+job+" status running")
}

func (d *discoveringPlugin) options(job string) map[string]string {
	d.t.Helper()
	code, body := d.call("config "+testTemplateID+":"+job+" get", "")
	require.Equal(d.t, "200", code, body)
	var options map[string]string
	require.NoError(d.t, json.Unmarshal([]byte(body), &options))
	return options
}

func (d *discoveringPlugin) command(command, options string) {
	d.t.Helper()
	code, body := d.call("config "+command, options)
	require.Contains(d.t, []string{"200", "202"}, code, "%s: %s", command, body)
}

// stockRule returns the rule that Netdata installs.
func stockRule(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../config/java/sd/jvm.conf")
	require.NoError(t, err)
	return string(data)
}

// documentedExceptions returns the stock file with the example of its comment. It loads
// the agent into all applications except billing* and ledger.
func documentedExceptions(t *testing.T) string {
	t.Helper()
	rule := stockRule(t)
	example := regexp.MustCompile(`include: '!.*'`).FindString(rule)
	require.NotEmpty(t, example)
	for line, change := range map[string]string{
		"load: never":  "load: runtime",
		"include: '*'": example,
	} {
		line, change = "\n    "+line+"\n", "\n    "+change+"\n"
		require.Equal(t, 1, strings.Count(rule, line))
		rule = strings.Replace(rule, line, change, 1)
	}
	return rule
}

// ruleForm returns a file of the discovery as the dashboard sends it.
func ruleForm(t *testing.T, rule string) string {
	t.Helper()
	var file struct {
		Discoverer struct {
			JVM struct {
				Load    string `yaml:"load"    json:"load"`
				Include string `yaml:"include" json:"include"`
			} `yaml:"jvm" json:"jvm"`
		} `yaml:"discoverer" json:"discoverer"`
		Services []struct {
			ID       string `yaml:"id"              json:"id"`
			Match    string `yaml:"match"           json:"match"`
			Template string `yaml:"config_template" json:"config_template"`
		} `yaml:"services" json:"services"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(rule), &file))
	data, err := json.Marshal(file)
	require.NoError(t, err)
	return string(data)
}

// discoveryForm returns the settings of the discovery as the dashboard sends them.
func discoveryForm(t *testing.T, load host.Load, include string) string {
	t.Helper()
	form := make(map[string]any)
	require.NoError(t, json.Unmarshal([]byte(ruleForm(t, stockRule(t))), &form))
	form["discoverer"] = map[string]any{"jvm": map[string]any{
		"load":    load,
		"include": include,
	}}
	data, err := json.Marshal(form)
	require.NoError(t, err)
	return string(data)
}

func TestDiscoveredJobLivesWithItsApplication(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	f.Proc.Remove(1)
	d := startDiscovery(t, f, stockRule(t))
	d.wait(0, regexp.QuoteMeta("CONFIG "+pipelineID+" status running"))
	code, reason := d.call("config "+pipelineID+" test", ruleForm(t, stockRule(t)))
	require.Equal(t, "422", code, reason)
	require.Contains(t, reason, "hidepid")
	d.advance(time.Hour)

	young := d.add("young.jar", 0)
	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	d.waitForJobs(map[string]string{"checkout@checkout": "running"})
	require.Equal(t, map[string]string{
		"application": "checkout",
		"service":     "checkout",
		"load":        "never",
	}, d.options("checkout@checkout"))
	require.Contains(t, d.row("young").detail,
		"Netdata creates the job young@young when the application has been running for a minute. If it ends earlier, add the job")
	code, reason = d.call("config "+pipelineID+" test", ruleForm(t, stockRule(t)))
	require.Equal(t, "200", code, reason)

	// A deployment of a new version that takes almost ten minutes, with failed lists.
	offset := d.mark()
	d.remove(f.JVM.PID)
	d.remove(young.PID)
	f.Proc.Remove(1)
	require.Eventually(t, func() bool { _, err := d.host.Applications(); return err != nil }, waitLimit, time.Millisecond)
	d.advance(9 * time.Minute)
	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	d.passes()
	next := fakeproc.JVM(d.nextPID, fakehost.Account, "checkout-1.5.jar")
	next.Application.Service = "checkout"
	d.addJVM(next, 0)
	d.nextPID++
	d.waitForStatus("checkout", "Not monitored")
	d.advance(time.Hour)
	d.passes()
	d.requireUntouched(offset, "checkout@checkout")
	require.NotContains(t, d.jobs(), "young@young")

	d.remove(next.PID)
	d.advance(10 * time.Minute)
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":checkout@checkout delete"))
	require.NotContains(t, d.out.from(0), "CHART 'java_checkout@checkout", "a job that never loads has no charts")
	require.Empty(t, f.Attached())
	require.Equal(t, "127.0.0.1:0", f.Address(), "the receiver was never opened")
}

func TestOptIn(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, stockRule(t))
	for _, jar := range []string{otherJAR, "billing-api.jar", "ledger.jar", "refused.jar"} {
		d.add(jar, time.Hour)
	}
	loads := func(want map[string]string) {
		t.Helper()
		got := make(map[string]string)
		require.Eventually(t, func() bool {
			jobs := d.jobs()
			for name := range want {
				if jobs[name] != "running" {
					return false
				}
				// A changed rule can delete the job right after it was listed.
				code, body := d.call("config "+testTemplateID+":"+name+" get", "")
				var options map[string]string
				if code != "200" || json.Unmarshal([]byte(body), &options) != nil {
					return false
				}
				got[name] = options["load"]
			}
			return maps.Equal(got, want)
		}, waitLimit, 50*time.Millisecond, "waiting for %v, got %v", want, got)
	}
	loads(map[string]string{
		"checkout@checkout": "never", "orders@orders": "never", "billing-api@billing-api": "never",
		"ledger@ledger": "never", "refused@refused": "never",
	})
	require.Contains(t, d.row("checkout").detail, "The job checkout@checkout loads no agent")

	// One application.
	d.job(newConfig(fakehost.JAR, host.LoadRuntime), "update", "running")
	d.waitForStatus("checkout", "Waiting for data")
	require.Len(t, f.Attached(), 1)
	// Saved without a change, this is a decision, too.
	d.job(newConfig("refused.jar", host.LoadNever), "update", "running")

	// All others, except some. The first change of a rule from a file replaces its jobs.
	d.command(pipelineID+" update", ruleForm(t, documentedExceptions(t)))
	loads(map[string]string{
		"checkout@checkout": "runtime", "orders@orders": "runtime", "billing-api@billing-api": "never",
		"ledger@ledger": "never", "refused@refused": "never",
	})
	d.waitForStatus("orders", "Waiting for data")
	require.Len(t, f.Attached(), 2)

	// Back. The edits stay.
	offset := d.mark()
	d.command(pipelineID+" update", ruleForm(t, stockRule(t)))
	loads(map[string]string{"checkout@checkout": "runtime", "orders@orders": "never", "refused@refused": "never"})
	d.requireUntouched(offset, "checkout@checkout")
	d.requireUntouched(offset, "refused@refused")
	d.requireUntouched(offset, "ledger@ledger")

	// The end of the application, its return, and a restart of the job manager.
	d.remove(f.JVM.PID)
	d.remove(otherPID)
	d.advance(10 * time.Minute)
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":orders@orders delete"))
	d.addJVM(f.JVM, time.Hour)
	d.passes()
	d.requireUntouched(offset, "checkout@checkout")
	require.Equal(t, "runtime", d.options("checkout@checkout")["load"])

	// Without its edit, the job stays away until the application is gone for long
	// enough. The Function says what works instead.
	d.job(newConfig(fakehost.JAR, host.LoadRuntime), "remove", "")
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":checkout@checkout delete"))
	d.passes()
	require.NotContains(t, d.jobs(), "checkout@checkout")
	d.advance(time.Minute)
	require.Contains(t, d.row("checkout").detail,
		`Otherwise add the job checkout@checkout with application "checkout", service "checkout" and load "startup" or "runtime".`)
	d.create(newConfig(fakehost.JAR, host.LoadRuntime))
	loads(map[string]string{"checkout@checkout": "runtime"})
}

func TestRuleInAFileOptsIn(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	fromFile := newConfig("refused.jar", host.LoadNever)
	d := startDiscovery(t, f, documentedExceptions(t), fromFile)
	d.add("billing-api-2.0.jar", time.Hour)
	d.add("refused.jar", time.Hour)
	d.waitForJobs(map[string]string{
		"checkout@checkout": "running", "billing-api@billing-api-2_0": "running", "refused@refused": "running",
	})
	d.waitForStatus("checkout", "Waiting for data")
	require.Equal(t, "never", d.options("refused@refused")["load"], "the job from the file wins")
	require.Len(t, f.Attached(), 1)
}

func TestJobsWithoutDiscovery(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	fromFile := newConfig("file.jar", host.LoadNever)
	d := startDiscovery(t, f, stockRule(t), fromFile)
	d.add("file.jar", time.Hour)
	disabled := d.add("disabled.jar", time.Hour)
	d.add("added.jar", time.Hour)
	all := map[string]string{
		"checkout@checkout": "running", "file@file": "running", "disabled@disabled": "running", "added@added": "running",
	}
	d.waitForJobs(all)
	d.job(newConfig("added.jar", host.LoadNever), "update", "running")

	// A disabled job stays disabled when its application returns.
	d.job(newConfig("disabled.jar", host.LoadNever), "disable", "disabled")
	d.advance(time.Minute)
	require.Contains(t, d.row("disabled").detail, "If the job disabled@disabled exists, enable or restart it.")
	offset := d.mark()
	d.remove(disabled.PID)
	d.advance(10 * time.Minute)
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":disabled@disabled delete"))
	d.addJVM(disabled, time.Hour)
	d.requireStaysDisabled(offset, "disabled@disabled")
	d.requireUntouched(offset, "checkout@checkout")

	d.command(pipelineID+" disable", "")
	d.waitForJobs(map[string]string{"file@file": "running", "added@added": "running"})
	require.Contains(t, d.row("checkout").detail, "the service discovery jvm is off")
	offset = d.mark()
	d.command(pipelineID+" enable", "")
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":checkout@checkout status running"))
	d.requireStaysDisabled(offset, "disabled@disabled")
}

func TestDiscoveryDisabledInItsFile(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, strings.Replace(stockRule(t), "disabled: no", "disabled: yes", 1),
		newConfig("file.jar", host.LoadNever))
	d.add("file.jar", time.Hour)
	d.waitForJobs(map[string]string{"file@file": "running"})
	d.waitForStatus("checkout", "Not monitored")
	require.Contains(t, d.row("checkout").detail, "the service discovery jvm is off")
	require.NotContains(t, d.out.from(0), "CONFIG "+pipelineID)

	// The user can still add it.
	d.wait(0, "CONFIG "+pipelineTemplateID+" create accepted template ")
	d.command(pipelineTemplateID+" add jvm", ruleForm(t, stockRule(t)))
	d.waitForJobs(map[string]string{"file@file": "running", "checkout@checkout": "running"})
}

func TestDiscoveredJobsSurviveARestartOfTheJobManager(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, stockRule(t))
	d.waitForJobs(map[string]string{"checkout@checkout": "running"})
	// The restart meets a deployment.
	d.remove(f.JVM.PID)
	offset := d.mark()
	require.NoError(t, d.agent.Restart(t.Context()))
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":checkout@checkout status running"))
}

// Any local account can choose the names of its applications.
func TestHostileNames(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, stockRule(t))
	names := []string{
		`{{ .Name }}`, `{{ job "name" "x" }}`, `"quoted"`, `it's`, "back`tick", `back\slash`, `\n`, `a, "load": "runtime"`,
		"${env:PATH}", "${store:vault:a:b}", "${file:etc}", "true", "null", "~", "123", "1e5", "0x1f", "2026-12-28 x", "- a", "a: b",
		"# a", "&a", "*a", "!a", "%a", "=", "<<", " a ", "日本語", "e\u0301", "🙂", "a|b", "a=b", "DISABLE", "CONFIG",
		strings.Repeat("a", 251), strings.Repeat("日", 83),
	}
	want := map[string]string{"checkout@checkout": "running"}
	jobOf := make(map[string]string)
	for i, name := range names {
		p := fakeproc.JVM(d.nextPID, fakehost.Account, name+".jar")
		p.Application.Service = fmt.Sprintf("service%d", i)
		d.nextPID++
		d.addJVM(p, time.Hour)
		p.Application.Name = name
		jobOf[name] = p.Application.JobName()
		want[p.Application.JobName()] = "running"
	}
	require.Len(t, want, len(names)+1)
	d.waitForJobs(want)
	for name, job := range jobOf {
		assert.Equal(t, name, d.options(job)["application"])
		assert.Equal(t, "never", d.options(job)["load"])
	}
	for line := range strings.SplitSeq(d.out.from(0), "\n") {
		word, _, _ := strings.Cut(line, " ")
		assert.NotEqual(t, "DISABLE", word)
	}

	// The dashboard saves what it got. A reference stays text.
	reference := jobOf["${env:PATH}"]
	code, form := d.call("config "+testTemplateID+":"+reference+" get", "")
	require.Equal(t, "200", code)
	offset := d.mark()
	d.command(testTemplateID+":"+reference+" update", form)
	d.wait(offset, regexp.QuoteMeta("CONFIG "+testTemplateID+":"+reference+" status running"))
	require.Equal(t, "${env:PATH}", d.options(reference)["application"])
	require.NotContains(t, d.out.from(0), os.Getenv("PATH"))
}

func TestApplicationsWithOneJobName(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, documentedExceptions(t))
	first, second := fakeproc.JVM(otherPID, fakehost.Account, "a.b.jar"), fakeproc.JVM(otherPID+1, fakehost.Account, "a_b.jar")
	first.Application.Service, second.Application.Service = "shop", "shop"
	d.addJVM(first, time.Hour)
	d.addJVM(second, time.Minute)
	d.nextPID = otherPID + 2
	d.waitForStatus("a.b", "Waiting for data")
	require.Equal(t, "a.b", d.options("a_b@shop")["application"])
	row := d.row("a_b")
	require.Equal(t, "Not monitored", row.status)
	require.Contains(t, row.detail, `Another application, "a.b" of the service "shop", has the same job name a_b@shop.`)

	d.remove(first.PID)
	d.advance(10 * time.Minute)
	d.waitForStatus("a_b", "Waiting for data")
	require.Equal(t, "a_b", d.options("a_b@shop")["application"])
}

// A typo in an exclusion must be found before the agent is in the wrong application.
func TestTestFindsAMistakeInThePattern(t *testing.T) {
	t.Parallel()
	d := startDiscovery(t, fakehost.New(t), stockRule(t))
	d.waitForJobs(map[string]string{"checkout@checkout": "running"})
	code, reason := d.call("config "+pipelineID+" test", discoveryForm(t, host.LoadRuntime, "!Checkout *"))
	require.Equal(t, "422", code, reason)
	require.Contains(t, reason, "no running application matches pattern 1 of include")
	code, reason = d.call("config "+pipelineID+" test", discoveryForm(t, host.LoadRuntime, "!checkout *"))
	require.Equal(t, "200", code, reason)
}

func TestWrongSettingsOfTheDiscovery(t *testing.T) {
	t.Parallel()
	d := startDiscovery(t, fakehost.New(t), stockRule(t))
	d.waitForJobs(map[string]string{"checkout@checkout": "running"})
	offset := d.mark()
	for include, want := range map[string]string{
		" ":           "include is empty",
		"!checkout":   "include only excludes applications",
		"check[out *": "pattern 1 of include has a syntax error",
		"* !checkout": "pattern 1 of include matches every application",
	} {
		for command, wantCode := range map[string]string{"test": "400", "update": "422"} {
			code, reason := d.call("config "+pipelineID+" "+command, discoveryForm(t, host.LoadRuntime, include))
			require.Equal(t, wantCode, code, reason)
			require.Contains(t, reason, want, command)
		}
	}
	code, reason := d.call("config "+pipelineID+" update", discoveryForm(t, "runtim", "*"))
	require.Equal(t, "422", code, reason)
	require.Contains(t, reason, "load must be")
	d.passes()
	d.requireUntouched(offset, "checkout@checkout")
}

func TestWrongSettingInTheFileOfTheDiscovery(t *testing.T) {
	t.Parallel()
	f := fakehost.New(t)
	d := startDiscovery(t, f, strings.Replace(stockRule(t), "load: never\n", "load: runtim\n", 1))
	d.wait(0, regexp.QuoteMeta("CONFIG "+pipelineID+" status failed"))
	d.waitForStatus("checkout", "Not monitored")
	require.Empty(t, d.jobs())
	d.command(pipelineID+" update", discoveryForm(t, host.LoadRuntime, "*"))
	d.waitForStatus("checkout", "Waiting for data")
}

func TestTestOfAJobNeedsItsApplication(t *testing.T) {
	t.Parallel()
	d := startDiscovery(t, fakehost.New(t), stockRule(t))
	d.waitForJobs(map[string]string{"checkout@checkout": "running"})
	missing := newConfig("missing.jar", host.LoadRuntime)
	code, reason := d.call("config "+testTemplateID+" test "+missing.Name, payload(t, missing))
	require.Equal(t, "422", code, reason)
	require.Contains(t, reason, "no running application")
}
