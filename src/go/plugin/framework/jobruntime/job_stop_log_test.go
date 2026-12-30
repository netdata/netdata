// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

// A job that is told to stop while it works does not report that as a failure. Every other failure stays visible.
func TestJobStoppedAtWorkIsNoFailure(t *testing.T) {
	failure := errors.New("real failure")

	for name, test := range map[string]struct {
		work    stopLogWork
		stopIn  string // the call during which the job is told to stop
		v2Only  bool   // V1 Collect returns no error
		visible bool
	}{
		"stop during init":  {work: stopLogWork{init: context.Canceled}, stopIn: "init"},
		"stop during check": {work: stopLogWork{check: failure}, stopIn: "check"},
		"stop during collect": {
			work: stopLogWork{collect: context.Canceled, write: ErrOutputFenced}, stopIn: "collect", v2Only: true,
		},
		"stop closes the output": {work: stopLogWork{write: ErrOutputFenced}, stopIn: "collect"},
		"init fails":             {work: stopLogWork{init: failure}, visible: true},
		"check fails":            {work: stopLogWork{check: failure}, visible: true},
		"collect fails":          {work: stopLogWork{collect: failure}, v2Only: true, visible: true},
		"output fails":           {work: stopLogWork{write: failure}, visible: true},
		"stop closes the output and its state is not restored": {
			work: stopLogWork{write: errors.Join(ErrOutputFenced, failure)}, stopIn: "collect", visible: true,
		},
	} {
		for version, newJob := range map[string]func(stopLogWork, *logger.Logger) stopLogJob{
			"v1": newStopLogJobV1,
			"v2": newStopLogJobV2,
		} {
			if test.v2Only && version == "v1" {
				continue
			}
			t.Run(version+" "+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				test.work.enter = func(call string) {
					if call == test.stopIn {
						cancel()
					}
				}
				var logs bytes.Buffer
				job := newJob(test.work, logger.NewWithWriter(&logs))

				err := job.detect(ctx)
				if test.work.init != nil || test.work.check != nil {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					job.runOnce(ctx)
				}

				var problems []string
				for line := range strings.Lines(logs.String()) {
					if !strings.Contains(line, "level=info") && !strings.Contains(line, "level=debug") {
						problems = append(problems, line)
					}
				}
				if test.visible {
					require.Contains(t, strings.Join(problems, ""), failure.Error())
				} else {
					require.Empty(t, problems)
				}
			})
		}
	}
}

// stopLogWork is what the calls of a job return. enter runs at the start of each collector call.
type stopLogWork struct {
	init, check, collect, write error
	enter                       func(call string)
}

type stopLogJob struct {
	detect  func(context.Context) error
	runOnce func(context.Context)
}

func newStopLogJobV1(work stopLogWork, log *logger.Logger) stopLogJob {
	job := newTestJob()
	job.Logger = log
	job.out = writeFunc(func([]byte) (int, error) { return 0, work.write })
	job.module = &collectorapi.MockCollectorV1{
		InitFunc:  func(context.Context) error { work.enter("init"); return work.init },
		CheckFunc: func(context.Context) error { work.enter("check"); return work.check },
		ChartsFunc: func() *collectorapi.Charts {
			return &collectorapi.Charts{
				{ID: "id", Title: "title", Units: "units", Dims: collectorapi.Dims{{ID: "value"}}},
			}
		},
		CollectFunc: func(context.Context) map[string]int64 {
			work.enter("collect")
			return map[string]int64{"value": 1}
		},
	}
	return stopLogJob{
		detect:  job.AutoDetectionManaged,
		runOnce: func(context.Context) { job.runOnce() },
	}
}

func newStopLogJobV2(work stopLogWork, log *logger.Logger) stopLogJob {
	store := metrix.NewCollectorStore()
	job := newTestJobV2(&mockModuleV2{
		store:     store,
		template:  chartTemplateV2(),
		initFunc:  func(context.Context) error { work.enter("init"); return work.init },
		checkFunc: func(context.Context) error { work.enter("check"); return work.check },
		collectFunc: func(context.Context) error {
			work.enter("collect")
			store.Write().SnapshotMeter("apache").Gauge("workers_busy").Observe(7)
			return work.collect
		},
	}, writeFunc(func([]byte) (int, error) { return 0, work.write }))
	job.Logger = log
	return stopLogJob{
		detect: job.AutoDetectionManaged,
		runOnce: func(ctx context.Context) {
			job.setRunContext(ctx, func() {})
			job.runOnce()
		},
	}
}
