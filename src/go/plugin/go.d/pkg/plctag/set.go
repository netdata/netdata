// SPDX-License-Identifier: GPL-3.0-or-later

package plctag

import (
	"math"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

const (
	deviceStatusMetric = "device_status"
	tagsReadMetric     = "tags_read"
	tagsFailedMetric   = "tags_failed"
	pollDurationMetric = "poll_duration"
	pollRequestsMetric = "poll_requests"

	StatusOnline  = "online"
	StatusOffline = "offline"
)

// Poll is the outcome of one round of reads.
type Poll struct {
	// Values holds what the device returned, by tag index. A tag that could not be read is absent.
	Values map[int]float64
	// Online is false when the device could not be reached, or stopped answering during the poll.
	Online   bool
	Duration time.Duration
	Requests int
}

// Set is the metrics and charts of one job.
type Set struct {
	tags    []tagMetric
	status  metrix.StateSetInstrument
	read    metrix.SnapshotGauge
	failed  metrix.SnapshotGauge
	elapsed metrix.SnapshotGauge
	sent    metrix.SnapshotGauge
}

type tagMetric struct {
	scale   float64
	offset  float64
	observe func(metrix.SampleValue, ...metrix.LabelSet)
}

// NewSet creates the instruments of validated tags.
func NewSet(store metrix.CollectorStore, tags []Config) *Set {
	meter := store.Write().SnapshotMeter("")
	set := &Set{
		status:  meter.StateSet(deviceStatusMetric, metrix.WithStateSetStates(StatusOnline, StatusOffline)),
		read:    meter.Gauge(tagsReadMetric),
		failed:  meter.Gauge(tagsFailedMetric),
		elapsed: meter.Gauge(pollDurationMetric, metrix.WithFloat(true)),
		sent:    meter.Gauge(pollRequestsMetric),
	}
	for _, tag := range tags {
		labels := make([]metrix.Label, 0, len(tag.Labels))
		for _, key := range tag.labelKeys() {
			labels = append(labels, metrix.Label{
				Key:   key,
				Value: tag.Labels[key],
			})
		}
		m := tagMetric{
			scale:  tag.scale(),
			offset: tag.Offset,
		}
		tagMeter := meter.WithLabels(labels...)
		if tag.kind() == KindCounter {
			m.observe = tagMeter.Counter(tagMetricName(tag.Name), metrix.WithFloat(true)).ObserveTotal
		} else {
			m.observe = tagMeter.Gauge(tagMetricName(tag.Name), metrix.WithFloat(true)).Observe
		}
		set.tags = append(set.tags, m)
	}
	return set
}

// Write publishes a poll. A device that is offline has only its status: nothing else was measured, except the values
// it returned before it stopped answering.
func (s *Set) Write(poll Poll) {
	state := StatusOffline
	if poll.Online {
		state = StatusOnline
	}
	s.status.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{state: true},
	})

	read := 0
	for i, raw := range poll.Values {
		tag := s.tags[i]
		value := raw*tag.scale + tag.offset
		// A float register can hold a bit pattern that is no number, often a sensor fault.
		if math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		tag.observe(value)
		read++
	}

	if !poll.Online {
		return
	}
	s.read.Observe(float64(read))
	s.failed.Observe(float64(len(s.tags) - read))
	s.elapsed.Observe(float64(poll.Duration.Microseconds()) / 1000)
	s.sent.Observe(float64(poll.Requests))
}

func tagMetricName(name string) string { return "tag_" + name }

// NewTemplateSet returns the charts of a job. extra adds the charts only one protocol has.
func NewTemplateSet(module string, tags []Config, extra ...charttpl.Group) (*chartengine.TemplateSet, error) {
	groups := append([]charttpl.Group{DeviceCharts()}, extra...)
	groups = append(groups, tagCharts(tags))
	return chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: []chartengine.TemplateEntry{{
			ID:               module,
			ContextNamespace: module,
			Groups:           groups,
		}},
	})
}

// DeviceCharts are the same for every tag configuration.
func DeviceCharts() charttpl.Group {
	return charttpl.Group{
		Family: "Device",
		Metrics: []string{
			deviceStatusMetric,
			tagsReadMetric,
			tagsFailedMetric,
			pollDurationMetric,
			pollRequestsMetric,
		},
		Charts: []charttpl.Chart{
			{
				Title:   "Device Status",
				Context: "device_status",
				Units:   "status",
				Type:    "stacked",
				Dimensions: []charttpl.Dimension{
					{
						Selector: deviceStatusMetric + `{` + deviceStatusMetric + `="` + StatusOnline + `"}`,
						Name:     StatusOnline,
					},
					{
						Selector: deviceStatusMetric + `{` + deviceStatusMetric + `="` + StatusOffline + `"}`,
						Name:     StatusOffline,
					},
				},
			},
			{
				Title:   "Tags by Read Result",
				Context: "tags",
				Units:   "tags",
				Type:    "stacked",
				Dimensions: []charttpl.Dimension{
					{
						Selector: tagsReadMetric,
						Name:     "read",
					},
					{
						Selector: tagsFailedMetric,
						Name:     "failed",
					},
				},
			},
			{
				Title:   "Poll Duration",
				Context: "poll_duration",
				Units:   "ms",
				Dimensions: []charttpl.Dimension{{
					Selector: pollDurationMetric,
					Name:     "duration",
				}},
			},
			{
				Title:   "Read Requests per Poll",
				Context: "poll_requests",
				Units:   "requests",
				Dimensions: []charttpl.Dimension{{
					Selector: pollRequestsMetric,
					Name:     "requests",
				}},
			},
		},
	}
}

func tagCharts(tags []Config) charttpl.Group {
	group := charttpl.Group{
		Family:           "Tags",
		ContextNamespace: "tag",
	}
	seen := make(map[string]bool)
	for _, tag := range tags {
		if seen[tag.Name] {
			continue
		}
		seen[tag.Name] = true

		metric := tagMetricName(tag.Name)
		chart := charttpl.Chart{
			Title:   title(tag.Name),
			Family:  tag.Family,
			Context: tag.Name,
			Units:   tag.unit(),
			// Configuration defines the tags. One that cannot be read is still there, so its chart keeps a gap.
			Lifecycle: &charttpl.Lifecycle{
				ExpireAfterCycles: new(0),
			},
			Dimensions: []charttpl.Dimension{{
				Selector: metric,
				Name:     "value",
			}},
		}
		if keys := tag.labelKeys(); len(keys) > 0 {
			chart.Instances = &charttpl.Instances{
				ByLabels: keys,
			}
		}
		group.Metrics = append(group.Metrics, metric)
		group.Charts = append(group.Charts, chart)
	}
	return group
}

func title(name string) string {
	words := strings.Fields(strings.ReplaceAll(name, "_", " "))
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	return strings.Join(words, " ")
}
