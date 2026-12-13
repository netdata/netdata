// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
	"github.com/stretchr/testify/require"
)

type vfsMapReader struct {
	batch                         vfs.WitnessBatch
	apps                          []vfs.AppCounter
	cgroups                       []vfs.CgroupCounter
	drainErr                      error
	appErr, cgroupErr             error
	terminalAppErr                error
	deleteAppErr, deleteCgroupErr error
	deletedApps                   []appImage
	deletedCgroups                []uint64
}

func (r *vfsMapReader) Drain() (vfs.WitnessBatch, error) {
	if r.drainErr != nil {
		return vfs.WitnessBatch{}, r.drainErr
	}
	batch := r.batch
	r.batch.Witnesses = nil
	return batch, nil
}

func (r *vfsMapReader) SetWitnessReader(process.ProcReader) error { return nil }

func (r *vfsMapReader) ReadApps() ([]vfs.AppCounter, error) { return r.apps, r.appErr }

func (r *vfsMapReader) ReadTerminalApps() ([]vfs.AppCounter, error) {
	var rows []vfs.AppCounter
	for _, row := range r.apps {
		if row.TerminalNS != 0 {
			rows = append(rows, row)
		}
	}
	return rows, r.terminalAppErr
}

func (r *vfsMapReader) DeleteApp(process process.ProcessIdentity, generation uint64) error {
	if r.deleteAppErr != nil {
		return r.deleteAppErr
	}
	r.deletedApps = append(r.deletedApps, appImage{process, generation})
	r.apps = slices.DeleteFunc(r.apps, func(row vfs.AppCounter) bool {
		return row.Process == process && row.ImageID == generation
	})
	return nil
}

func (r *vfsMapReader) DeleteCgroup(id uint64) error {
	if r.deleteCgroupErr != nil {
		return r.deleteCgroupErr
	}
	r.deletedCgroups = append(r.deletedCgroups, id)
	r.cgroups = slices.DeleteFunc(r.cgroups, func(row vfs.CgroupCounter) bool { return row.ID == id })
	return nil
}

func (r *vfsMapReader) ReadCgroups() ([]vfs.CgroupCounter, error) {
	return r.cgroups, r.cgroupErr
}

func (r *vfsMapReader) ScopeFailures() (vfs.ScopeFailures, error) { return vfs.ScopeFailures{}, nil }

var (
	vfsReaderID = process.ProcReader{PIDNamespace: 1, TID: 7}
	vfsWorker   = appImage{process.ProcessIdentity{TGID: 10, StartBootNS: 13}, 9}
)

func newVFSMapSubscription(reader *vfsMapReader) *Subscription {
	return &Subscription{runtime: scopedRuntime{
		counts: newScopedCounts(),
		vfs:    newVFSScopes(reader),
		job:    "vfs",
		warn:   func(string, ...any) {},
	}}
}

func testVFSActivity(calls uint64) vfs.Snapshot {
	sample := vfs.Snapshot{ReadBytes: calls * 3, WriteBytes: calls * 7}
	for i := range sample.Calls {
		sample.Calls[i] = calls * uint64(i+1)
		sample.Errors[i] = sample.Calls[i] / 2
	}
	return sample
}

func testVFSApp(image appImage, calls, at uint64) vfs.AppCounter {
	return vfs.AppCounter{
		Process: image.process, ImageID: image.generation, LastNS: at,
		Counts: testVFSActivity(calls), CountsValid: true,
	}
}

func addVFSProof(r *vfsMapReader, image appImage, to, calls uint64, valid bool) {
	addVFSBracket(r, image, to, calls, calls, valid)
}

func addVFSBracket(r *vfsMapReader, image appImage, to, first, closing uint64, valid bool) {
	for i, calls := range []uint64{first, closing} {
		r.batch.Witnesses = append(r.batch.Witnesses, vfs.Witness{
			Event: process.Event{
				Kind: process.ProcWitness, SubjectPID: image.process.TGID, TimeNS: to - 2 + uint64(i),
				Process: image.process, ImageID: image.generation, Reader: vfsReaderID,
			},
			Counts: testVFSActivity(calls), CountsValid: valid,
		})
	}
}

func applyVFSScan(t *testing.T, s *Subscription, image appImage, group string, at uint64) {
	t.Helper()
	var rows []appRow
	if group != "" {
		rows = []appRow{{PID: image.process.TGID, From: at - 3, To: at, ID: group, Name: group}}
	}
	s.runtime.applyApps(t.Context(), &appClassification{
		message: classification{end: at + 1, apps: rows},
	}, 0, false)
}

func vfsScopeSample(t *testing.T, sub *Subscription) map[string]vfs.Snapshot {
	t.Helper()
	got := make(map[string]vfs.Snapshot)
	require.NoError(t, sub.Collect(func() error { return nil }, func(s Series) {
		for _, label := range s.Labels {
			if label.Key == "app_id" || label.Key == "scope_target" {
				got[label.Value] = vfs.Snapshot{
					Calls: [vfs.OperationCount]uint64{
						s.Total(process.VFSRead), s.Total(process.VFSWrite), s.Total(process.VFSOpen),
						s.Total(process.VFSCreate), s.Total(process.VFSUnlink), s.Total(process.VFSFsync),
					},
					Errors: [vfs.OperationCount]uint64{
						s.Total(process.VFSReadError), s.Total(process.VFSWriteError), s.Total(process.VFSOpenError),
						s.Total(process.VFSCreateError), s.Total(process.VFSUnlinkError), s.Total(process.VFSFsyncError),
					},
					ReadBytes: s.Total(process.VFSReadBytes), WriteBytes: s.Total(process.VFSWriteBytes),
				}
			}
		}
	}))
	return got
}

func subscribeVFSMapFeed(
	t *testing.T, r *vfsMapReader, warn func(string, ...any),
) (*Subscription, func(classification)) {
	t.Helper()
	svc, opened, _ := testFeed()
	sub, err := svc.SubscribeVFS(t.Context(), r, warn)
	require.NoError(t, err)
	t.Cleanup(sub.remove)

	publish := ebpftest.Receive(t, opened)
	ack := make(chan struct{})
	enrollment := appEnrollment(ack)
	enrollment.readerPIDNS = vfsReaderID.PIDNamespace
	enrollment.readerTID = vfsReaderID.TID
	publish(enrollment)
	sub.update()
	ebpftest.Receive(t, ack)
	return sub, publish
}

func publishVFSMapScan(r *vfsMapReader, publish func(classification), owner string, at, first, closing uint64) {
	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, closing, at-1)}
	addVFSBracket(r, vfsWorker, at, first, closing, true)
	publish(classification{
		role: "apps",
		apps: []appRow{{PID: vfsWorker.process.TGID, From: at - 3, To: at, ID: owner, Name: owner}},
		end:  at + 1,
	})
}

func TestVFSMapQueuedScansPreserveAttributionOrder(t *testing.T) {
	for name, disconnect := range map[string]bool{"connected": false, "disconnected": true} {
		t.Run(name, func(t *testing.T) {
			r := &vfsMapReader{}
			sub, publish := subscribeVFSMapFeed(t, r, t.Logf)
			publishVFSMapScan(r, publish, "old", 10, 0, 2)
			sub.update()

			// The same process image moves at the middle cut. The old owner
			// receives work through that cut, and the new owner starts there.
			publishVFSMapScan(r, publish, "old", 20, 6, 6)
			publishVFSMapScan(r, publish, "new", 30, 12, 12)
			publishVFSMapScan(r, publish, "new", 40, 20, 20)
			if disconnect {
				publish(classification{role: "apps", closed: true})
			}
			sub.update()
			sub.update() // An idle delivery must not replay claimed scans.

			require.Equal(t, map[string]vfs.Snapshot{
				"old": testVFSActivity(12),
				"new": testVFSActivity(8),
			}, vfsScopeSample(t, sub))
		})
	}
}

func TestVFSMapQueuedScansRecoverAfterOverflow(t *testing.T) {
	r := &vfsMapReader{}
	var warnings []string
	sub, publish := subscribeVFSMapFeed(t, r, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	publishVFSMapScan(r, publish, "old", 10, 0, 2)
	sub.update()
	require.Equal(t, map[string]vfs.Snapshot{"old": testVFSActivity(2)}, vfsScopeSample(t, sub))

	// The evicted frame can hide a change of owner. The four retained
	// frames still carry their own opening and closing witnesses.
	publishVFSMapScan(r, publish, "old", 20, 4, 4)
	publishVFSMapScan(r, publish, "temporary", 30, 4, 6)
	publishVFSMapScan(r, publish, "new", 40, 8, 8)
	publishVFSMapScan(r, publish, "new", 50, 10, 10)
	publishVFSMapScan(r, publish, "new", 60, 12, 12)
	sub.update()
	require.Equal(t, map[string]vfs.Snapshot{
		"temporary": testVFSActivity(4), "new": testVFSActivity(4),
	}, vfsScopeSample(t, sub))
	require.Equal(t, []string{"vfs missed 1 apps classification scans; app rates may undercount"}, warnings)

	publishVFSMapScan(r, publish, "new", 70, 16, 16)
	sub.update()
	require.Equal(t, testVFSActivity(8), vfsScopeSample(t, sub)["new"])
	publishVFSMapScan(r, publish, "new", 80, 20, 20)
	sub.update()
	require.Equal(t, testVFSActivity(12), vfsScopeSample(t, sub)["new"])
}

func TestVFSMapLateSubscriberKeepsFirstCompleteScan(t *testing.T) {
	anchor, publish := subscribeVFSMapFeed(t, &vfsMapReader{}, t.Logf)
	r := &vfsMapReader{}
	sub, err := anchor.service.SubscribeVFS(t.Context(), r, t.Logf)
	require.NoError(t, err)
	t.Cleanup(sub.remove)
	sub.update()

	publishVFSMapScan(r, publish, "partial", 10, 2, 6)
	publishVFSMapScan(r, publish, "complete", 20, 8, 12)
	sub.update()
	require.Equal(t, map[string]vfs.Snapshot{"complete": testVFSActivity(4)}, vfsScopeSample(t, sub))
}

func TestVFSMapDiscardedScanReleasesOnlyCoveredTerminalRows(t *testing.T) {
	for _, failure := range []string{"witness loss", "failed drain"} {
		t.Run(failure, func(t *testing.T) {
			r := &vfsMapReader{}
			sub, publish := subscribeVFSMapFeed(t, r, t.Logf)
			first, later := vfsWorker, vfsWorker
			later.generation++
			r.apps = []vfs.AppCounter{testVFSApp(first, 4, 14), testVFSApp(later, 6, 24)}
			r.apps[0].TerminalNS, r.apps[1].TerminalNS = 15, 25

			for i, end := range []uint64{20, 30} {
				if failure == "failed drain" {
					r.drainErr = errors.New("temporary witness read failure")
				} else {
					r.batch.WitnessLoss++
				}
				publish(classification{role: "apps", end: end})
				sub.update()
				r.drainErr = nil
				require.Empty(t, vfsScopeSample(t, sub))
				require.Equal(t, []appImage{first, later}[:i+1], r.deletedApps)
			}
		})
	}
}

func TestVFSMapFirstAppProofDoesNotRequireLiveCounterSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available bool
	}{
		{"unavailable", false},
		{"ahead of witnesses", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &vfsMapReader{appErr: errors.New("temporary map read failure")}
			sub := newVFSMapSubscription(r)
			require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))

			if tc.available {
				r.appErr = nil
				r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 12, 21)}
			}
			addVFSBracket(r, vfsWorker, 20, 8, 10, true)
			applyVFSScan(t, sub, vfsWorker, "new", 20)
			require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["new"])

			addVFSProof(r, vfsWorker, 30, 12, true)
			applyVFSScan(t, sub, vfsWorker, "new", 30)
			require.Equal(t, testVFSActivity(4), vfsScopeSample(t, sub)["new"])
		})
	}
}

func TestVFSMapFirstAppProofExcludesEarlierActivity(t *testing.T) {
	r := &vfsMapReader{apps: []vfs.AppCounter{testVFSApp(vfsWorker, 2, 4)}}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{ID: "container", Cgroup: 12}}})

	// The same image does I/O under its old name after enrollment, then
	// changes names before the classifier observes it for the first time.
	r.apps[0] = testVFSApp(vfsWorker, 10, 19)
	r.cgroups = []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(10), CountsValid: true}}
	addVFSBracket(r, vfsWorker, 20, 8, 10, true)
	applyVFSScan(t, sub, vfsWorker, "new", 20)
	require.Equal(t, map[string]vfs.Snapshot{
		"container": testVFSActivity(10),
		"new":       testVFSActivity(2),
	}, vfsScopeSample(t, sub))
}

func TestVFSMapAttributionAcrossReclassificationAndExit(t *testing.T) {
	r := &vfsMapReader{apps: []vfs.AppCounter{testVFSApp(vfsWorker, 4, 10)}}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{
		{ID: "container", Cgroup: 12},
		{ID: "service", Cgroup: 17, Service: true},
	}})

	// The first app counter delta spans the opening and closing witnesses.
	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 8, 24)}
	addVFSBracket(r, vfsWorker, 20, 4, 6, true)
	applyVFSScan(t, sub, vfsWorker, "old", 20)
	expect := map[string]vfs.Snapshot{"old": testVFSActivity(2), "container": {}, "service": {}}
	require.Equal(t, expect, vfsScopeSample(t, sub))

	// Kernel cgroup at completion controls the two cgroup series, even
	// when the process later moves. Its application changes only at proof.
	r.cgroups = []vfs.CgroupCounter{
		{ID: 12, Counts: testVFSActivity(6), CountsValid: true},
		{ID: 17, Counts: testVFSActivity(4), CountsValid: true},
	}
	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 16, 34)}
	addVFSProof(r, vfsWorker, 30, 10, true)
	applyVFSScan(t, sub, vfsWorker, "new", 30)
	expect = map[string]vfs.Snapshot{
		"old": testVFSActivity(6), "new": {}, "container": testVFSActivity(6), "service": testVFSActivity(4),
	}
	require.Equal(t, expect, vfsScopeSample(t, sub))

	// The old image has stopped running, so no closing stat is available
	// for it in the next complete scan. Include its last six completions.
	applyVFSScan(t, sub, vfsWorker, "", 40)
	expect = map[string]vfs.Snapshot{
		"new": testVFSActivity(6), "container": testVFSActivity(6), "service": testVFSActivity(4),
	}
	require.Equal(t, expect, vfsScopeSample(t, sub))
	applyVFSScan(t, sub, vfsWorker, "", 50)
	delete(expect, "new")
	require.Equal(t, expect, vfsScopeSample(t, sub))

	// Reuse of the numeric PID is a new image. A late first proof starts at
	// the opening witness, so earlier unclassified work is not backfilled.
	reused := appImage{process.ProcessIdentity{TGID: vfsWorker.process.TGID, StartBootNS: 55}, vfsWorker.generation}
	r.apps = append(r.apps, testVFSApp(reused, 12, 57))
	addVFSBracket(r, reused, 60, 10, 12, true)
	applyVFSScan(t, sub, reused, "reused", 60)
	expect["reused"] = testVFSActivity(2)
	require.Equal(t, expect, vfsScopeSample(t, sub))
}

func TestVFSMapAttributionSkipsUnknownAppIntervals(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	addVFSBracket(r, vfsWorker, 10, 0, 4, true)
	applyVFSScan(t, sub, vfsWorker, "old", 10)
	require.Equal(t, testVFSActivity(4), vfsScopeSample(t, sub)["old"])

	// An unstable witness can verify identity without settling a move.
	// Increments straddling this cut cannot be assigned to either owner.
	addVFSProof(r, vfsWorker, 20, 0, false)
	applyVFSScan(t, sub, vfsWorker, "new", 20)
	require.Equal(t, map[string]vfs.Snapshot{"new": {}}, vfsScopeSample(t, sub))
	addVFSProof(r, vfsWorker, 30, 8, true)
	applyVFSScan(t, sub, vfsWorker, "new", 30)
	require.Equal(t, vfs.Snapshot{}, vfsScopeSample(t, sub)["new"])

	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 12, 44)}
	// A missing row's live counter was sampled too late to settle the
	// previous assignment. Never move the unknown delta to the next owner.
	applyVFSScan(t, sub, vfsWorker, "", 40)
	require.Empty(t, vfsScopeSample(t, sub))
	addVFSProof(r, vfsWorker, 50, 14, true)
	applyVFSScan(t, sub, vfsWorker, "third", 50)
	require.Equal(t, vfs.Snapshot{}, vfsScopeSample(t, sub)["third"])
	addVFSProof(r, vfsWorker, 60, 16, true)
	applyVFSScan(t, sub, vfsWorker, "third", 60)
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["third"])

	// A replacement publisher cannot backfill activity across the gap.
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), process.ProcReader{}))
	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 24, 64)}
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	addVFSBracket(r, vfsWorker, 70, 24, 26, true)
	applyVFSScan(t, sub, vfsWorker, "replacement", 70)
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["replacement"])
}

func TestVFSMapCgroupDiscoveryAndUnreadableBoundary(t *testing.T) {
	r := &vfsMapReader{cgroups: []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(2), CountsValid: true}}}
	sub := newVFSMapSubscription(r)
	require.Empty(t, vfsScopeSample(t, sub))
	classify := func(name string) {
		sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: name}}})
	}
	classify("known")
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["known"])
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["known"])

	// Dropping the boundary when the native snapshot fails may hide work
	// belonging to the former scope. The next good reading rebaselines it.
	r.cgroupErr = errors.New("map read failed")
	classify("new")
	require.Equal(t, map[string]vfs.Snapshot{"new": {}}, vfsScopeSample(t, sub))
	r.cgroupErr = nil
	r.cgroups[0].Counts = testVFSActivity(4)
	require.Equal(t, vfs.Snapshot{}, vfsScopeSample(t, sub)["new"])
	r.cgroups[0].Counts = testVFSActivity(6)
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["new"])
}

func TestVFSMapWitnessWithoutActivityDoesNotRetainBaseline(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	addVFSProof(r, vfsWorker, 10, 0, true)
	applyVFSScan(t, sub, vfsWorker, "idle", 10)
	applyVFSScan(t, sub, vfsWorker, "", 20)
	require.Empty(t, sub.runtime.vfs.appBaselines)
}

func TestVFSMapCgroupGapBeforeAdmission(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	classify := func(name string) {
		sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: name}}})
	}
	classify("old")
	r.cgroupErr = errors.New("map read failed")
	classify("new")
	require.Empty(t, sub.runtime.vfs.cgroupBaselines)

	r.cgroupErr = nil
	r.cgroups = []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(4), CountsValid: true}}
	require.Equal(t, vfs.Snapshot{}, vfsScopeSample(t, sub)["new"])
	r.cgroups[0].Counts = testVFSActivity(6)
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["new"])
}

func TestVFSMapTerminalAppWaitsForAcceptedOmission(t *testing.T) {
	r := &vfsMapReader{}
	sub, publish := subscribeVFSMapFeed(t, r, t.Logf)
	publishVFSMapScan(r, publish, "old", 10, 0, 2)
	sub.update()

	publishVFSMapScan(r, publish, "old", 20, 6, 6)
	publishVFSMapScan(r, publish, "new", 30, 10, 10)
	r.apps[0] = testVFSApp(vfsWorker, 14, 30)
	r.apps[0].TerminalNS = 31
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["old"])
	require.Empty(t, r.deletedApps, "the queued scans still need the old cut")
	sub.update()
	require.Equal(t, map[string]vfs.Snapshot{
		"old": testVFSActivity(10), "new": {},
	}, vfsScopeSample(t, sub))
	require.Empty(t, r.deletedApps, "the latest accepted scan still represents the image")

	r.deleteAppErr = errors.New("temporary delete failure")
	publish(classification{role: "apps", end: 41})
	sub.update()
	require.Equal(t, testVFSActivity(4), vfsScopeSample(t, sub)["new"])
	require.Empty(t, r.deletedApps)
	r.deleteAppErr = nil
	require.Empty(t, vfsScopeSample(t, sub), "deletion retry did not replay the settled delta")
	require.Equal(t, []appImage{vfsWorker}, r.deletedApps)
	require.Empty(t, sub.runtime.vfs.appBaselines)
}

func TestVFSMapRetriesTerminalAppSnapshot(t *testing.T) {
	r := &vfsMapReader{}
	var warnings []string
	sub, publish := subscribeVFSMapFeed(t, r, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	publishVFSMapScan(r, publish, "known", 10, 0, 2)
	sub.update()
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["known"])

	r.apps[0] = testVFSApp(vfsWorker, 8, 15)
	r.apps[0].TerminalNS = 16
	r.apps[0].CountsValid = false
	r.terminalAppErr = errors.New("temporary snapshot failure")
	publish(classification{role: "apps", end: 21})
	sub.update()
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["known"])
	require.Empty(t, r.deletedApps)

	require.Equal(t, []string{"reading terminal VFS app counters: temporary snapshot failure"}, warnings)
	r.terminalAppErr = nil
	r.apps[0].CountsValid = true
	require.Equal(t, testVFSActivity(8), vfsScopeSample(t, sub)["known"])
	require.Equal(t, []appImage{vfsWorker}, r.deletedApps)
	require.Empty(t, vfsScopeSample(t, sub))
}

func TestVFSMapFailedOmissionDoesNotPinAnAbsentImageAfterWithdrawal(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	addVFSProof(r, vfsWorker, 10, 0, true)
	applyVFSScan(t, sub, vfsWorker, "idle", 10)
	r.appErr = errors.New("temporary map read failure")
	applyVFSScan(t, sub, vfsWorker, "", 20)
	require.Contains(t, sub.runtime.vfs.appTails, vfsWorker)

	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), process.ProcReader{}))
	r.appErr = nil
	require.Empty(t, vfsScopeSample(t, sub))
	require.Empty(t, sub.runtime.vfs.appTails)
}

func TestVFSMapReassignedImageSettlesAfterOlderOmissionFailed(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	addVFSBracket(r, vfsWorker, 10, 0, 2, true)
	applyVFSScan(t, sub, vfsWorker, "old", 10)
	require.Equal(t, testVFSActivity(2), vfsScopeSample(t, sub)["old"])

	r.appErr = errors.New("temporary map read failure")
	applyVFSScan(t, sub, vfsWorker, "", 20)
	addVFSProof(r, vfsWorker, 30, 10, true)
	applyVFSScan(t, sub, vfsWorker, "new", 30)

	r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 16, 35)}
	r.apps[0].TerminalNS = 36
	applyVFSScan(t, sub, vfsWorker, "", 40)
	require.Equal(t, map[string]vfs.Snapshot{"new": testVFSActivity(6)}, vfsScopeSample(t, sub))
	require.Equal(t, []appImage{vfsWorker}, r.deletedApps)
	require.Empty(t, sub.runtime.vfs.appTails)
	require.Empty(t, vfsScopeSample(t, sub))
}

func TestVFSMapReclaimsUnownedTerminalApps(t *testing.T) {
	other := appImage{process.ProcessIdentity{TGID: 11, StartBootNS: 14}, 9}
	r := &vfsMapReader{apps: []vfs.AppCounter{
		testVFSApp(vfsWorker, 4, 10), testVFSApp(other, 6, 12),
	}}
	r.apps[0].TerminalNS = 11
	sub := newVFSMapSubscription(r)
	require.Empty(t, vfsScopeSample(t, sub))
	require.Equal(t, []appImage{vfsWorker}, r.deletedApps)
	require.Len(t, r.apps, 1, "an image with no terminal fence may still write")

	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
	r.apps[0].TerminalNS = 13
	require.Empty(t, vfsScopeSample(t, sub))
	require.Len(t, r.deletedApps, 1, "an enrolled reader needs an accepted scan fence")
	require.NoError(t, sub.runtime.setWitnessReader(t.Context(), process.ProcReader{}))
	require.Empty(t, vfsScopeSample(t, sub))
	require.Equal(t, []appImage{vfsWorker, other}, r.deletedApps)
}

func TestVFSMapSettlesTerminalCgroupBeforeDeleting(t *testing.T) {
	r := &vfsMapReader{cgroups: []vfs.CgroupCounter{{
		ID: 12, Counts: testVFSActivity(6), TerminalNS: 10, CountsValid: false,
	}}}
	sub := newVFSMapSubscription(r)
	require.Empty(t, vfsScopeSample(t, sub))
	require.Empty(t, r.deletedCgroups)

	r.cgroups[0].CountsValid = true
	r.deleteCgroupErr = errors.New("temporary delete failure")
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: "known"}}})
	require.Equal(t, testVFSActivity(6), vfsScopeSample(t, sub)["known"])
	require.Empty(t, r.deletedCgroups)

	r.deleteCgroupErr = nil
	require.Equal(t, testVFSActivity(6), vfsScopeSample(t, sub)["known"])
	require.Equal(t, []uint64{12}, r.deletedCgroups)
	require.Empty(t, sub.runtime.vfs.cgroupBaselines)
}

func TestVFSMapTerminalCgroupHonorsWithdrawal(t *testing.T) {
	r := &vfsMapReader{}
	sub := newVFSMapSubscription(r)
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: "known"}}})
	r.cgroups = []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(6), CountsValid: true}}
	sub.runtime.setCgroups(t.Context(), &classification{closed: true})

	r.cgroups[0].Counts = testVFSActivity(8)
	r.cgroups[0].TerminalNS = 10
	require.Equal(t, testVFSActivity(6), vfsScopeSample(t, sub)["known"])
	require.Equal(t, []uint64{12}, r.deletedCgroups)
	require.Empty(t, sub.runtime.counts.cgroups, "terminal I/O after withdrawal did not create an unresolved owner")
	require.Empty(t, vfsScopeSample(t, sub))
}

func TestVFSMapSettlesCoveredTerminalAppWhenAssignmentsClear(t *testing.T) {
	for _, reason := range []string{"disconnect", "replacement", "witness loss"} {
		t.Run(reason, func(t *testing.T) {
			for _, covered := range []bool{true, false} {
				name := "after accepted cut"
				if covered {
					name = "within accepted cut"
				}
				t.Run(name, func(t *testing.T) {
					r := &vfsMapReader{}
					sub := newVFSMapSubscription(r)
					require.NoError(t, sub.runtime.setWitnessReader(t.Context(), vfsReaderID))
					addVFSBracket(r, vfsWorker, 20, 0, 6, true)
					applyVFSScan(t, sub, vfsWorker, "known", 20)
					require.Equal(t, testVFSActivity(6), vfsScopeSample(t, sub)["known"])

					last, terminal := uint64(22), uint64(23)
					if covered {
						last, terminal = 20, 21
					}
					r.apps = []vfs.AppCounter{testVFSApp(vfsWorker, 8, last)}
					r.apps[0].TerminalNS = terminal
					switch reason {
					case "disconnect":
						require.NoError(t, sub.runtime.setWitnessReader(t.Context(), process.ProcReader{}))
					case "replacement":
						replacement := process.ProcReader{PIDNamespace: 1, TID: vfsReaderID.TID + 1}
						require.NoError(t, sub.runtime.setWitnessReader(t.Context(), replacement))
					case "witness loss":
						r.batch.WitnessLoss++
						_, err := sub.runtime.drain()
						require.NoError(t, err)
					}

					if covered {
						require.Equal(t, map[string]vfs.Snapshot{"known": testVFSActivity(8)}, vfsScopeSample(t, sub))
						require.Equal(t, []appImage{vfsWorker}, r.deletedApps)
					} else {
						require.Empty(t, vfsScopeSample(t, sub))
					}
					require.Empty(t, vfsScopeSample(t, sub), "the verified tail was delivered once")
				})
			}
		})
	}
}

func TestVFSMapCgroupCanCompleteInitialDiscoveryAfterRebase(t *testing.T) {
	r := &vfsMapReader{cgroups: []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(4), CountsValid: true}}}
	sub := newVFSMapSubscription(r)
	sub.runtime.invalidateCgroups(1)
	require.Empty(t, vfsScopeSample(t, sub), "rebase seeds counts without starting discovery")
	require.Empty(t, sub.runtime.counts.cgroups)

	r.cgroups[0].Counts = testVFSActivity(6)
	r.cgroups[0].TerminalNS = 10
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: "known"}}})
	require.Equal(t, map[string]vfs.Snapshot{"known": testVFSActivity(2)}, vfsScopeSample(t, sub))
	require.Equal(t, []uint64{12}, r.deletedCgroups)
}

func TestVFSMapTerminalCgroupDoesNotReopenExpiredDiscovery(t *testing.T) {
	r := &vfsMapReader{cgroups: []vfs.CgroupCounter{{ID: 12, Counts: testVFSActivity(4), CountsValid: true}}}
	sub := newVFSMapSubscription(r)
	for range 2 {
		sub.runtime.setCgroups(t.Context(), &classification{})
	}
	require.Empty(t, sub.runtime.counts.cgroups)

	r.cgroups[0].Counts = testVFSActivity(6)
	r.cgroups[0].TerminalNS = 10
	sub.runtime.setCgroups(t.Context(), &classification{cgroups: []cgroupRow{{Cgroup: 12, ID: "late"}}})
	require.Equal(t, map[string]vfs.Snapshot{"late": {}}, vfsScopeSample(t, sub))
	require.Equal(t, []uint64{12}, r.deletedCgroups)
}
