// SPDX-License-Identifier: GPL-3.0-or-later

package tensorust_research

import (
	"math"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	items, age, capped                                   metrix.SnapshotGauge
	salaryDisclosed                                      metrix.SnapshotGauge
	likesKnown, commentsKnown, likesTotal, commentsTotal metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		items:           meter.Gauge("sample_items"),
		age:             meter.Gauge("sample_age"),
		capped:          meter.Gauge("sample_capped"),
		salaryDisclosed: meter.Gauge("salary_disclosed"),
		likesKnown:      meter.Gauge("likes_known"),
		commentsKnown:   meter.Gauge("comments_known"),
		likesTotal:      meter.Gauge("likes_total"),
		commentsTotal:   meter.Gauge("comments_total"),
	}
}

func (m metrics) observe(source string, sample *sample, now time.Time) {
	m.items.Observe(float64(*sample.Coverage.ItemCount))
	m.age.Observe(math.Max(0, now.Sub(sample.Coverage.ObservedAt).Seconds()))
	capped := 0.0
	if *sample.Coverage.CapReached {
		capped = 1
	}
	m.capped.Observe(capped)

	if source == "linkedin-jobs" {
		count := 0
		for _, row := range sample.Items {
			if row.Salary != nil && strings.TrimSpace(*row.Salary) != "" {
				count++
			}
		}
		m.salaryDisclosed.Observe(float64(count))
		return
	}
	var likes, comments float64
	likesKnown, commentsKnown := 0, 0
	for _, row := range sample.Items {
		if row.Likes != nil {
			likes += float64(*row.Likes)
			likesKnown++
		}
		if row.Comments != nil {
			comments += float64(*row.Comments)
			commentsKnown++
		}
	}
	m.likesKnown.Observe(float64(likesKnown))
	m.commentsKnown.Observe(float64(commentsKnown))
	// Missing measurements remain gaps. Avoid publishing sums beyond exact float64 integer precision.
	if likesKnown > 0 && likes < 1<<53 {
		m.likesTotal.Observe(likes)
	}
	if commentsKnown > 0 && comments < 1<<53 {
		m.commentsTotal.Observe(comments)
	}
}
