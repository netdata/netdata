// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package as400

import (
	"context"
	"maps"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/as400/contexts"
)

func TestCollectActiveJobsSkipsAmbiguousWildcard(t *testing.T) {
	target := activeJobTarget{Number: "*", User: "APPMGR", Name: "MYAPP"}
	c := New()
	c.initOnce()
	c.CollectActiveJobs = c.CollectActiveJobs.WithDefault(true)
	c.activeJobTargets = []activeJobTarget{target}

	query := func(_ context.Context, _, _ string, assign func(string, string, bool)) error {
		assign("JOB_NUMBER", "123456", false)
		assign("THREAD_COUNT", "3", true)
		assign("JOB_NUMBER", "654321", false)
		assign("THREAD_COUNT", "9", true)
		return nil
	}

	if err := c.collectActiveJobsWithQuery(t.Context(), query); err != nil {
		t.Fatalf("collecting active jobs: %v", err)
	}
	if got, ok := c.mx.activeJobs[target.ID()]; ok {
		t.Fatalf("ambiguous wildcard published a sample with thread count %d", got.ThreadCount)
	}
}

func TestCollectActiveJobsKeepsWildcardNameAcrossRestart(t *testing.T) {
	target := activeJobTarget{Number: "*", User: "APPMGR", Name: "MYAPP"}
	c := New()
	c.CollectActiveJobs = c.CollectActiveJobs.WithDefault(true)
	c.activeJobTargets = []activeJobTarget{target}
	c.activeJobs = make(map[string]*activeJobMetrics)

	for _, poll := range []struct {
		number string
	}{
		{number: "123456"},
		{number: "654321"},
	} {
		c.mx = &metricsData{activeJobs: make(map[string]activeJobInstanceMetrics)}
		query := func(_ context.Context, _, _ string, assign func(string, string, bool)) error {
			assign("JOB_NAME", poll.number+"/APPMGR/MYAPP", false)
			assign("JOB_NUMBER", poll.number, false)
			assign("THREAD_COUNT", "3", true)
			return nil
		}

		if err := c.collectActiveJobsWithQuery(t.Context(), query); err != nil {
			t.Fatalf("collecting job %s: %v", poll.number, err)
		}
		meta := c.activeJobs[target.ID()]
		if meta.qualifiedName != "APPMGR/MYAPP" {
			t.Errorf("job %s: chart name = %q, want APPMGR/MYAPP", poll.number, meta.qualifiedName)
		}
		if meta.jobNumber != poll.number {
			t.Errorf("live job number = %q, want %s", meta.jobNumber, poll.number)
		}
		if got := c.mx.activeJobs[target.ID()].ThreadCount; got != 3 {
			t.Errorf("job %s: collected thread count = %d, want 3", poll.number, got)
		}
	}
}

type activeJobChartExporter func()

func (export activeJobChartExporter) CollectOnce() error {
	export()
	return nil
}

func TestWildcardActiveJobChartUpdatesLabelsWithoutChangingID(t *testing.T) {
	const key = "*/APPMGR/MYAPP"
	const threadsContext = "as400.activejob_threads"

	c := New()
	c.initOnce()
	if err := c.Collector.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.RegisterContexts(contexts.GetAllContexts()...)
	c.SetImpl(activeJobChartExporter(c.exportActiveJobMetrics))
	c.activeJobTargets = []activeJobTarget{
		{Number: "*", User: "APPMGR", Name: "MYAPP"},
	}
	c.mx.activeJobs[key] = activeJobInstanceMetrics{ThreadCount: 3}

	var chartID string
	for i, poll := range []struct {
		number string
		status string
	}{
		{number: "123456", status: "RUN"},
		{number: "654321", status: "DLYW"},
	} {
		if i == 1 {
			// Simulate a collection gap long enough for the chart to expire.
			chart := c.Charts().Get(chartID)
			chart.Obsolete = true
			chart.SetCreated(true)
		}

		c.activeJobs[key] = &activeJobMetrics{
			qualifiedName: "APPMGR/MYAPP",
			jobNumber:     poll.number,
			jobStatus:     poll.status,
			subsystem:     "QBATCH",
			jobType:       "BCH",
		}
		c.Collector.Collect(t.Context())

		count := 0
		for _, chart := range *c.Charts() {
			if chart.Ctx != threadsContext {
				continue
			}
			count++
			if i == 0 {
				chartID = chart.ID
			}
		}
		if count != 1 {
			t.Errorf("poll %d: got %d thread charts, want 1", i+1, count)
		}
		chart := c.Charts().Get(chartID)
		if chart == nil {
			t.Fatalf("poll %d: original chart %q is missing", i+1, chartID)
		}
		if i == 1 && (chart.Obsolete || chart.IsCreated()) {
			t.Error("returning wildcard job should reactivate and republish the original chart")
		}

		labels := make(map[string]string)
		for _, label := range chart.Labels {
			labels[label.Key] = label.Value
		}
		want := map[string]string{
			"job_name":   "APPMGR/MYAPP",
			"job_number": poll.number,
			"job_status": poll.status,
			"subsystem":  "QBATCH",
			"job_type":   "BCH",
		}
		if !maps.Equal(labels, want) {
			t.Errorf("poll %d: labels = %v, want %v", i+1, labels, want)
		}
	}
}

func TestWildcardActiveJobsWithUnderscoresGetDistinctCharts(t *testing.T) {
	c := New()
	c.initOnce()
	if err := c.Collector.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.RegisterContexts(contexts.GetAllContexts()...)
	c.SetImpl(activeJobChartExporter(c.exportActiveJobMetrics))

	c.activeJobs["*/U/JOB_A"] = &activeJobMetrics{
		qualifiedName: "U/JOB_A", jobNumber: "123456",
	}
	c.activeJobs["*/U_JOB/A"] = &activeJobMetrics{
		qualifiedName: "U_JOB/A", jobNumber: "654321",
	}
	c.mx.activeJobs["*/U/JOB_A"] = activeJobInstanceMetrics{ThreadCount: 3}
	c.mx.activeJobs["*/U_JOB/A"] = activeJobInstanceMetrics{ThreadCount: 9}

	metrics := c.Collector.Collect(t.Context())
	got := make(map[string]int64)
	for _, chart := range *c.Charts() {
		if chart.Ctx != "as400.activejob_threads" {
			continue
		}
		if len(chart.Dims) != 1 {
			t.Fatalf("chart %q has %d dimensions, want 1", chart.ID, len(chart.Dims))
		}
		for _, label := range chart.Labels {
			if label.Key == "job_name" {
				got[label.Value] = metrics[chart.Dims[0].ID]
			}
		}
	}

	if len(got) != 2 || got["U/JOB_A"] != 3 || got["U_JOB/A"] != 9 {
		t.Fatalf("got thread metrics %v, want U/JOB_A=3 and U_JOB/A=9", got)
	}
}
