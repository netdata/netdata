// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

// The Function and the chart describe the same JVM. Without a job, only the
// Function does.
func TestStateOfAJVM(t *testing.T) {
	const (
		root  = "Root-owned JVMs are unsupported. Run the application with another account."
		noJob = `no job for checkout@checkout, held by ""`
	)
	service := fakeproc.JVM(fakeproc.PID, fakehost.Account, fakehost.JAR)
	neverRuns := detailNever(checkout)
	outcome := func(status string) protocol.Result {
		return protocol.Result{
			Status: status,
			Detail: "helper",
		}
	}
	rootOwned := func(f *fakehost.Host) { f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(0, 0)) }
	attachOff := func(f *fakehost.Host) {
		f.Proc.WriteOf(f.JVM.PID, "cmdline", "java\x00-XX:+DisableAttachMechanism\x00-jar\x00"+fakehost.JAR+"\x00")
	}
	young := func(f *fakehost.Host) { f.Proc.SetAge(0) }
	renamed := func(f *fakehost.Host) { f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n") }
	for name, test := range map[string]struct {
		// load is empty when the application has no job.
		load   Load
		marked bool
		agent  bool
		// refusal is what the launcher has left in the JVM.
		refusal string
		attempt protocol.Result
		// option is the age of the launch option, if the service has it.
		option time.Duration
		// change comes after the first list.
		change func(*fakehost.Host)

		status   string
		detail   string
		restart  bool
		jvms     JVMs
		admitted bool
		pending  bool
	}{
		"new": {load: LoadRuntime, status: statusQueued, detail: detailWaiting, jvms: JVMs{Waiting: 1}, pending: true},
		"young": {
			load: LoadRuntime, change: young,
			status: statusQueued, detail: jvm.ReasonStarting, jvms: JVMs{Waiting: 1},
		},
		"loaded before the restart": {
			load: LoadRuntime, marked: true, agent: true,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"marker without agent": {
			load: LoadRuntime, marked: true,
			status: protocol.Unknown, detail: detailPriorLoad, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"agent without marker": {
			load: LoadRuntime, agent: true,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"agent in a young JVM": {
			load: LoadRuntime, agent: true, change: young,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"refused by the launcher": {
			load: LoadRuntime, refusal: "options",
			status: protocol.Blocked, detail: protocol.RefusalDetail("options"), jvms: JVMs{Refused: 1},
		},
		"agent did not start": {
			load: LoadRuntime, refusal: "failed",
			status: protocol.Blocked, detail: protocol.RefusalDetail("failed"), restart: true, jvms: JVMs{Refused: 1},
		},
		"attachment disabled": {
			load: LoadRuntime, change: attachOff,
			status: statusUnsupported, detail: protocol.RefusalDetail(protocol.RefusedAttach), jvms: JVMs{Refused: 1},
		},
		"attachment disabled after a launch option": {
			load: LoadRuntime, agent: true, change: attachOff,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"loaded in this run": {
			load: LoadRuntime, marked: true, agent: true, attempt: outcome(protocol.Attached),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"marker removed after a load": {
			load: LoadRuntime, agent: true, attempt: outcome(protocol.Attached),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"marker and agent thread gone after a load": {
			load: LoadRuntime, attempt: outcome(protocol.Attached),
			status: protocol.Unknown, detail: detailPriorLoad, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"agent runs after an unconfirmed load": {
			load: LoadRuntime, marked: true, agent: true, attempt: outcome(protocol.Unknown),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"unconfirmed": {
			load: LoadRuntime, marked: true, attempt: outcome(protocol.Unknown),
			status: protocol.Unknown, detail: "helper", restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"helper did not start": {
			load: LoadRuntime, attempt: outcome(protocol.Unknown),
			status: protocol.Unknown, detail: "helper", jvms: JVMs{Refused: 1},
		},
		"refused by the helper": {
			load: LoadRuntime, attempt: outcome(protocol.Blocked),
			status: protocol.Blocked, detail: "helper", jvms: JVMs{Refused: 1},
		},
		"loaded by another installation after a refusal": {
			load: LoadRuntime, marked: true, agent: true, attempt: outcome(protocol.Blocked),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"launch option after a refusal": {
			load: LoadRuntime, agent: true, attempt: outcome(protocol.Blocked),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"refused by the list": {
			load: LoadRuntime, change: rootOwned,
			status: statusUnsupported, detail: root, jvms: JVMs{Refused: 1},
		},
		"refused by the list after a load": {
			load: LoadRuntime, marked: true, agent: true, change: rootOwned,
			status: statusUnsupported, detail: root, restart: true, jvms: JVMs{Refused: 1},
		},
		"missing from the list": {
			load: LoadRuntime, marked: true, agent: true, change: renamed,
			status: statusUnverified, detail: detailMissing, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"never": {load: LoadNever, status: statusNotMonitored, detail: neverRuns},
		"never and young": {
			load: LoadNever, change: young,
			status: statusNotMonitored, detail: neverRuns,
		},
		"never after a load": {
			load: LoadNever, marked: true, agent: true,
			status: statusNotMonitored, detail: neverRuns + detailNeverLoaded, restart: true,
		},
		"never after an unconfirmed load": {
			load: LoadNever, marked: true,
			status: statusNotMonitored, detail: neverRuns + detailNeverLoaded, restart: true,
		},
		"never without the marker": {
			load: LoadNever, agent: true,
			status: statusNotMonitored, detail: neverRuns + detailNeverLoaded, restart: true,
		},
		"never and refused by the launcher": {
			load: LoadNever, refusal: "stack",
			status: statusNotMonitored, detail: neverRuns,
		},
		"never and unsupported": {
			load: LoadNever, change: rootOwned,
			status: statusUnsupported, detail: root,
		},
		"never and missing from the list": {
			load: LoadNever, marked: true, agent: true, change: renamed,
			status: statusUnverified, detail: detailMissing, restart: true,
		},
		"startup": {
			load:   LoadStartup,
			status: statusChecking, detail: detailChecking, jvms: JVMs{NotLoaded: 1}, pending: true,
		},
		"startup and young": {
			load: LoadStartup, change: young,
			status: statusQueued, detail: jvm.ReasonStarting, jvms: JVMs{NotLoaded: 1},
		},
		"startup without the option": {
			load: LoadStartup, attempt: outcome(protocol.Ready),
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption), jvms: JVMs{NotLoaded: 1},
		},
		"startup with a later option": {
			load: LoadStartup, attempt: outcome(protocol.Ready), option: time.Second,
			status: statusRestart, detail: launchInstructions(service, false, false, laterOption), jvms: JVMs{NotLoaded: 1},
		},
		"startup with an option that has no effect": {
			load: LoadStartup, attempt: outcome(protocol.Ready), option: time.Hour,
			status: statusNoOption, detail: launchInstructions(service, false, false, lostOption), jvms: JVMs{NotLoaded: 1},
		},
		"startup refused by the check in spite of the option": {
			load: LoadStartup, attempt: outcome(protocol.Blocked), option: time.Second,
			status: protocol.Blocked, detail: "helper", jvms: JVMs{Refused: 1},
		},
		"startup refused by the check": {
			load: LoadStartup, attempt: outcome(protocol.Blocked),
			status: protocol.Blocked, detail: "helper", jvms: JVMs{Refused: 1},
		},
		"startup without an answer to the check": {
			load: LoadStartup, attempt: outcome(protocol.Unknown),
			status: protocol.Unknown, detail: "helper", jvms: JVMs{Refused: 1},
		},
		"startup refused by the launcher": {
			load: LoadStartup, refusal: "m30",
			status: protocol.Blocked, detail: protocol.RefusalDetail("m30"), jvms: JVMs{Refused: 1},
		},
		"startup and the agent did not start": {
			load: LoadStartup, refusal: "failed",
			status: protocol.Blocked, detail: protocol.RefusalDetail("failed"), restart: true, jvms: JVMs{Refused: 1},
		},
		"startup with the option": {
			load: LoadStartup, agent: true,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"startup with the option in a young JVM": {
			load: LoadStartup, agent: true, change: young,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"startup and the agent is later than the check": {
			load: LoadStartup, agent: true, attempt: outcome(protocol.Unknown),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"startup after a load": {
			load: LoadStartup, marked: true, agent: true,
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true, pending: true,
		},
		"startup after a load, checked": {
			load: LoadStartup, marked: true, agent: true, attempt: outcome(protocol.Ready),
			status: statusWaitingForData, detail: detailNoData, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"startup after an unconfirmed load": {
			load: LoadStartup, marked: true,
			status: protocol.Unknown, detail: detailPriorLoad, restart: true, jvms: JVMs{NoData: 1}, admitted: true, pending: true,
		},
		"startup and attachment disabled": {
			load: LoadStartup, change: attachOff,
			status: statusChecking, detail: detailChecking, jvms: JVMs{NotLoaded: 1}, pending: true,
		},
		"startup and unsupported": {
			load: LoadStartup, change: rootOwned,
			status: statusUnsupported, detail: root, jvms: JVMs{Refused: 1},
		},
		"startup and missing from the list": {
			load: LoadStartup, marked: true, agent: true, change: renamed,
			status: statusUnverified, detail: detailMissing, restart: true, jvms: JVMs{NoData: 1}, admitted: true,
		},
		"no job":              {status: statusNotMonitored, detail: noJob},
		"no job and young":    {change: young, status: statusNotMonitored, detail: noJob},
		"no job after a load": {marked: true, status: statusNotMonitored, detail: noJob, restart: true},
		"no job and unsupported": {
			change: rootOwned,
			status: statusUnsupported, detail: root,
		},
		"no job and missing from the list": {
			marked: true, change: renamed,
			status: statusUnverified, detail: detailMissing, restart: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			if test.marked {
				f.Mark(f.JVM.ID)
			}
			if test.agent {
				f.Proc.StartAgent(f.JVM.PID)
			}
			if test.refusal != "" {
				f.Proc.StartThread(f.JVM.PID, "netdata-"+test.refusal)
			}
			reg := newRegistration(h, checkout, test.load)
			if test.load != "" {
				h.registrations[checkout] = reg
			}
			h.refresh(t.Context())
			if test.attempt.Status != "" {
				if test.load == LoadStartup {
					reg.checked[f.JVM.ID] = test.attempt
				} else {
					reg.tried[f.JVM.ID] = test.attempt
				}
			}
			if test.option != 0 {
				addOption(t, h, "checkout.service", test.option)
			}
			if test.change != nil {
				test.change(f)
			}
			h.refresh(t.Context())

			want := javafunc.Application{
				Name:   fakehost.Application,
				Owner:  "checkout.service",
				JAR:    fakehost.JAR,
				JVM:    serviceLabel(f.JVM),
				PID:    f.JVM.PID,
				Status: test.status,
				Detail: test.detail,
			}
			if test.admitted {
				want.HTTP, want.Pools = "No requests yet", "No pools yet"
			}
			switch test.load {
			case "":
			case LoadNever:
				assert.Nil(t, reg.Collect().JVMs)
			default:
				assert.Equal(t, &test.jvms, reg.Collect().JVMs)
			}
			assert.Equal(t, []javafunc.Application{want}, applications(t, h))
			assert.Equal(t, test.restart, mayBeLoaded(t, h, want))
			assert.Equal(t, test.admitted, reg.ingress.Admitted(fakehost.Instance))
			assert.Equal(t, test.admitted, h.assess(h.targets[f.JVM.ID]).collects)
			var pending []jvm.Process
			if test.pending {
				pending = append(pending, h.targets[f.JVM.ID].Process)
			}
			assert.Equal(t, pending, h.pending)
			assert.Empty(t, f.Attached())
			assert.Empty(t, f.Checked())
		})
	}
}

// The lines for a systemd unit reach every JVM of the unit, so the other JVMs decide,
// too. Each case is about the JVM of the fake host, which could have the launch option.
func TestLaunchOptionConcernsEveryJVMOfTheUnit(t *testing.T) {
	const other = fakeproc.PID + 1
	service := fakeproc.JVM(fakeproc.PID, fakehost.Account, fakehost.JAR)
	replica := fakeproc.JVM(other, fakehost.Account, fakehost.JAR)
	third := fakeproc.JVM(other+1, fakehost.Account, fakehost.JAR)
	outcome := func(status string) func(*fakehost.Host, *Registration) {
		return func(_ *fakehost.Host, reg *Registration) { reg.checked[replica.ID] = protocol.Result{Status: status} }
	}
	// neighbor belongs to another application of the same unit.
	neighbor := fakeproc.JVM(other, fakehost.Account+1, "orders.jar")
	sameUnit := func(f *fakehost.Host, _ *Registration) {
		f.Proc.WriteOf(other, "cgroup", "0::/system.slice/checkout.service\n")
	}
	noService := "0::/user.slice/user-1.slice/session-1.scope\n"
	for name, test := range map[string]struct {
		other  jvm.Process
		change func(*fakehost.Host, *Registration)
		status string
		detail string
	}{
		"replica that could, too": {
			other: replica, change: outcome(protocol.Ready),
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"refused replica": {
			other: replica, change: outcome(protocol.Blocked),
			status: protocol.Blocked, detail: otherRefused(other),
		},
		"replica without an answer": {
			other: replica, change: outcome(protocol.Unknown),
			status: protocol.Blocked, detail: otherRefused(other),
		},
		"replica before its check": {
			other:  replica,
			status: statusChecking, detail: otherUnchecked(other),
		},
		"replica that has just started": {
			other: replica,
			change: func(f *fakehost.Host, _ *Registration) {
				f.Proc.WriteOf(other, "stat", fakeproc.Stat("java", "S", replica.StartTime+1))
			},
			status: statusChecking, detail: otherUnchecked(other),
		},
		"replica before its check and refused replica": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				f.Proc.Add(third)
				reg.checked[third.ID] = protocol.Result{Status: protocol.Blocked}
			},
			status: protocol.Blocked, detail: otherRefused(third.PID),
		},
		"refused replica and replica before its check": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				f.Proc.Add(third)
				outcome(protocol.Blocked)(f, reg)
			},
			status: protocol.Blocked, detail: otherRefused(other),
		},
		"unsupported replica": {
			other: replica,
			change: func(f *fakehost.Host, _ *Registration) {
				f.Proc.WriteOf(other, "cmdline", "java\x00-javaagent:other.jar\x00-jar\x00"+fakehost.JAR+"\x00")
			},
			status: protocol.Blocked, detail: otherRefused(other),
		},
		"replica with the option": {
			other:  replica,
			change: func(f *fakehost.Host, _ *Registration) { f.Proc.StartAgent(other) },
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"replica refused by the launcher": {
			other:  replica,
			change: func(f *fakehost.Host, _ *Registration) { f.Proc.StartThread(other, "netdata-stack") },
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"replica with a load while it ran": {
			other:  replica,
			change: func(f *fakehost.Host, _ *Registration) { f.Load(replica.ID) },
			status: statusChecking, detail: otherUnchecked(other),
		},
		"replica with a load while it ran that could, too": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				f.Load(replica.ID)
				outcome(protocol.Ready)(f, reg)
			},
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"refused replica with a load while it ran": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				f.Load(replica.ID)
				outcome(protocol.Blocked)(f, reg)
			},
			status: protocol.Blocked, detail: otherRefused(other),
		},
		"refused replica in another unit of this name": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				outcome(protocol.Blocked)(f, reg)
				f.Proc.WriteOf(other, "cgroup", "0::/system.slice/system-checkout.slice/checkout@1.service\n")
			},
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"other application in the unit": {
			other: neighbor, change: sameUnit,
			status: statusNoOption, detail: launchInstructions(service, true, false, noOption),
		},
		"refused replica and other application in the unit": {
			other: replica,
			change: func(f *fakehost.Host, reg *Registration) {
				outcome(protocol.Blocked)(f, reg)
				f.Proc.Add(fakeproc.JVM(third.PID, neighbor.UID, neighbor.JAR))
				f.Proc.WriteOf(third.PID, "cgroup", "0::/system.slice/checkout.service\n")
			},
			status: statusNoOption, detail: launchInstructions(service, true, false, noOption),
		},
		"program without -jar in the unit": {
			other: neighbor,
			change: func(f *fakehost.Host, reg *Registration) {
				sameUnit(f, reg)
				f.Proc.WriteOf(other, "cmdline", "java\x00-cp\x00/srv\x00org.example.Main\x00")
			},
			status: statusNoOption, detail: launchInstructions(service, true, false, noOption),
		},
		"other application in another unit": {
			other:  neighbor,
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
		"other application outside services": {
			other:  neighbor,
			change: func(f *fakehost.Host, _ *Registration) { f.Proc.WriteOf(other, "cgroup", noService) },
			status: statusNoOption, detail: launchInstructions(service, false, false, noOption),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			reg := enroll(h, checkout, LoadStartup)
			enroll(h, neighbor.Application, LoadNever)
			reg.checked[f.JVM.ID] = protocol.Result{Status: protocol.Ready}
			f.Proc.Add(test.other)
			if test.change != nil {
				test.change(f, reg)
			}
			h.refresh(t.Context())
			row := applications(t, h)[0]
			require.Equal(t, f.JVM.PID, row.PID)
			assert.Equal(t, test.status, row.Status)
			assert.Equal(t, test.detail, row.Detail)
			for _, p := range h.pending {
				require.Equal(t, checkout, p.Application, "load: never must not cause a check")
			}
		})
	}

	// The option in one java command reaches no other JVM.
	for name, second := range map[string]jvm.Process{"refused script": replica, "other application": neighbor} {
		t.Run("outside services, "+name, func(t *testing.T) {
			f, h := newHost(t)
			f.Proc.AddAccount(fakehost.Account, "shop")
			f.Proc.AddAccount(neighbor.UID, "shop2")
			f.Proc.Add(second)
			f.Proc.WriteOf(f.JVM.PID, "cgroup", noService)
			f.Proc.WriteOf(other, "cgroup", noService)
			app := checkout
			app.Service, app.Account = "", "shop"
			reg := enroll(h, app, LoadStartup)
			reg.checked[f.JVM.ID] = protocol.Result{Status: protocol.Ready}
			reg.checked[replica.ID] = protocol.Result{Status: protocol.Blocked}
			h.refresh(t.Context())
			require.Equal(t, launchInstructions(jvm.Process{}, false, false, noOption), applications(t, h)[0].Detail)
		})
	}
}

// A JVM that got the agent while it ran loses it with its next restart. The user must
// learn that before, and also how to keep it.
func TestLoadedJVMNeedsTheOptionForItsNextStart(t *testing.T) {
	const other = fakeproc.PID + 1
	service := fakeproc.JVM(fakeproc.PID, fakehost.Account, fakehost.JAR)
	replica := fakeproc.JVM(other, fakehost.Account, fakehost.JAR)
	neighbor := fakeproc.JVM(other, fakehost.Account+1, "orders.jar")
	outsideServices := func(_ *testing.T, f *fakehost.Host, _ *Host) {
		f.Proc.AddAccount(fakehost.Account, "shop")
		f.Proc.WriteOf(f.JVM.PID, "cgroup", "0::/user.slice/user-1.slice/session-1.scope\n")
	}
	optionAdded := func(age time.Duration) func(*testing.T, *fakehost.Host, *Host) {
		return func(t *testing.T, _ *fakehost.Host, h *Host) { addOption(t, h, "checkout.service", age) }
	}
	for name, test := range map[string]struct {
		load Load
		// outcome is the answer of the helper to the check.
		outcome string
		change  func(*testing.T, *fakehost.Host, *Host)
		app     jvm.Application
		// checks is how many JVMs the helper has to check.
		checks int
		detail string
	}{
		"possible": {checks: 1, detail: launchInstructions(service, false, true, noOption)},
		"added since then": {
			change: optionAdded(time.Second), checks: 1,
		},
		"without effect": {
			change: optionAdded(time.Hour), checks: 1, detail: launchInstructions(service, false, true, lostOption),
		},
		"refused": {
			outcome: protocol.Blocked, checks: 1,
			detail: detailLastRun + "The application cannot have the launch option as it is. detail of the helper",
		},
		"unknown": {outcome: protocol.Unknown, checks: 1, detail: detailLastRun + "detail of the helper"},
		"unknown in spite of the option": {
			outcome: protocol.Unknown, change: optionAdded(time.Second), checks: 1, detail: detailUnverifiedOption + "detail of the helper",
		},
		"unknown, and other programs use the option": {
			outcome: protocol.Unknown,
			change: func(t *testing.T, f *fakehost.Host, h *Host) {
				optionAdded(time.Second)(t, f, h)
				f.Proc.Add(neighbor)
				f.Proc.WriteOf(other, "cgroup", "0::/system.slice/checkout.service\n")
			},
			checks: 1, detail: detailLastRun + "detail of the helper",
		},
		"unknown, and the option had no effect": {
			outcome: protocol.Unknown, change: optionAdded(time.Hour), checks: 1, detail: detailLastRun + "detail of the helper",
		},
		"refused in spite of the option": {
			outcome: protocol.Blocked, change: optionAdded(time.Second), checks: 1,
			detail: detailLastRun + "The application cannot have the launch option as it is. detail of the helper",
		},
		"outside services": {
			app:    jvm.Application{Name: fakehost.Application, Account: "shop"},
			change: outsideServices, checks: 1, detail: launchInstructions(jvm.Process{}, false, true, noOption),
		},
		"every instance has it": {
			change: func(_ *testing.T, f *fakehost.Host, _ *Host) {
				f.Proc.Add(replica)
				f.Load(replica.ID)
			},
			checks: 2, detail: launchInstructions(service, false, true, noOption),
		},
		"other application in the unit": {
			change: func(_ *testing.T, f *fakehost.Host, _ *Host) {
				f.Proc.Add(neighbor)
				f.Proc.WriteOf(other, "cgroup", "0::/system.slice/checkout.service\n")
			},
			checks: 1, detail: launchInstructions(service, true, true, noOption),
		},
		"runtime loads it again": {load: LoadRuntime},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			h.sys.Now = func() time.Time { return exportTime }
			f.CheckOutcome = cmp.Or(test.outcome, protocol.Ready)
			f.Load(f.JVM.ID)
			if test.change != nil {
				test.change(t, f, h)
			}
			app := checkout
			if test.app != (jvm.Application{}) {
				app = test.app
			}
			reg := enroll(h, app, cmp.Or(test.load, LoadStartup))
			h.refresh(t.Context())
			body := fakehost.EncodeExport(t, readExport(t))
			require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
			row := applications(t, h)[0]
			require.Equal(t, statusCollecting, row.Status)
			require.Empty(t, row.Detail, "nothing is known before the check")

			var checks int
			for next := h.dispatch(); next != nil; next = h.dispatch() {
				require.False(t, next.loads())
				checks++
				h.settle(next, h.sys.Check(t.Context(), next.request()), false)
			}
			assert.Equal(t, test.checks, checks)
			for range 2 {
				row = applications(t, h)[0]
				assert.Equal(t, statusCollecting, row.Status)
				assert.Equal(t, test.detail, row.Detail)
				assert.Equal(t, 1, reg.Collect().JVMs.Collecting)
				h.refresh(t.Context())
				assert.Empty(t, h.pending, "one check is enough")
			}
			assert.Empty(t, f.Attached())
		})
	}
}

// A JVM exports before the helper answers, and also while the list misses it.
func TestStateAfterAnExport(t *testing.T) {
	for _, outcome := range []string{protocol.Attached, protocol.Unknown} {
		t.Run(outcome, func(t *testing.T) { testStateAfterAnExport(t, outcome) })
	}
}

func testStateAfterAnExport(t *testing.T, outcome string) {
	f, h := newHost(t)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	expect := func(status string, jvms JVMs) {
		t.Helper()
		assert.Equal(t, []string{status}, statuses(applications(t, h)))
		assert.Equal(t, &jvms, reg.Collect().JVMs)
	}
	expect(statusAttaching, JVMs{Waiting: 1})
	f.Load(f.JVM.ID)
	body := fakehost.EncodeExport(t, readExport(t))
	require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	expect(statusCollecting, JVMs{Collecting: 1})
	h.settle(next, protocol.Result{
		Status: outcome,
		Detail: "helper",
	}, false)
	expect(statusCollecting, JVMs{Collecting: 1})
	now = now.Add(SourceMaxAge)
	expect(statusNoFreshData, JVMs{NoData: 1})
	assert.Equal(t, detailNoFreshData, applications(t, h)[0].Detail)

	now = exportTime
	f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n")
	h.refresh(t.Context())
	expect(statusCollecting, JVMs{Collecting: 1})
	now = now.Add(SourceMaxAge)
	expect(statusUnverified, JVMs{NoData: 1})
}

func TestJVMsAreCountedPerApplication(t *testing.T) {
	f, h := newHost(t)
	gone := enroll(h, applicationOf("gone.jar"), LoadRuntime)
	orders := enroll(h, applicationOf("orders.jar"), LoadStartup)
	reg := enroll(h, checkout, LoadRuntime)
	require.Nil(t, reg.Collect().JVMs, "nothing is known before the first list")
	_, err := h.Applications()
	require.ErrorIs(t, err, errNotListed)

	for i, jar := range []string{fakehost.JAR, fakehost.JAR, "orders.jar", "orders.jar", "billing.jar"} {
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, jar))
	}
	f.Load(f.JVM.ID)
	h.refresh(t.Context())
	require.Equal(t, &JVMs{NoData: 1, Waiting: 2}, reg.Collect().JVMs)
	require.Equal(t, &JVMs{NotLoaded: 2}, orders.Collect().JVMs)
	require.Equal(t, new(JVMs), gone.Collect().JVMs, "zeros, because the list is complete")

	f.Proc.Remove(1)
	h.refresh(t.Context())
	require.Nil(t, reg.Collect().JVMs)
	require.Nil(t, gone.Collect().JVMs)
}

// Two applications can share a job name, and only one of them has the job.
func TestApplicationWithoutJob(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "a_b.jar"))
	h.refresh(t.Context())
	details := func() []string {
		var out []string
		for _, row := range applications(t, h) {
			assert.Equal(t, statusNotMonitored, row.Status)
			out = append(out, row.Detail)
		}
		return out
	}
	const checkoutDetail = `no job for checkout@checkout, held by ""`
	require.Equal(t, []string{`no job for a_b@a_b, held by ""`, checkoutDetail}, details())
	enroll(h, applicationOf("a.b.jar"), LoadNever)
	require.Equal(t, []string{`no job for a_b@a_b, held by "a.b"`, checkoutDetail}, details())
}

func TestFailedJobTellsItsReason(t *testing.T) {
	f, h := newHost(t)
	now := time.Now()
	h.sys.Now = func() time.Time { return now }
	listen := h.sys.Listen
	h.sys.Listen = func(string, string) (net.Listener, error) { return nil, errors.New("address already in use") }
	start(t, h)
	_, err := h.Register(checkout, LoadRuntime)
	require.Error(t, err)
	require.Contains(t, waitForStatus(t, h, statusNotMonitored).Detail, err.Error())

	h.mu.Lock()
	now = now.Add(time.Hour)
	h.mu.Unlock()
	require.NotContains(t, waitForStatus(t, h, statusNotMonitored).Detail, err.Error(), "nobody has tried it lately")

	_, err = h.Register(checkout, LoadRuntime)
	require.Error(t, err)
	h.sys.Listen = listen
	_, withdraw := register(t, h, checkout, LoadRuntime)
	waitForStatus(t, h, statusWaitingForData)
	withdraw()
	require.NotContains(t, waitForStatus(t, h, statusNotMonitored).Detail, "in use", "the last start worked")
	require.Len(t, f.Attached(), 1)
}

func TestOrderOfTheRows(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Remove(f.JVM.PID)
	for i, unit := range []string{"b.service", "a@2.service", "b.service", "a@1.service"} {
		p := fakeproc.JVM(fakeproc.PID+i, fakehost.Account, "orders.jar")
		f.Proc.Add(p)
		f.Proc.WriteOf(p.PID, "cgroup", "0::/system.slice/"+unit+"\n")
	}
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+9, fakehost.Account, "billing.jar"))
	h.refresh(t.Context())
	var got []string
	for _, row := range applications(t, h) {
		got = append(got, fmt.Sprintf("%s %s %d", row.Name, row.Owner, row.PID-fakeproc.PID))
	}
	require.Equal(t, []string{
		"billing billing.service 9", "orders a@.service 1", "orders a@.service 3", "orders b.service 0", "orders b.service 2",
	}, got)
}
