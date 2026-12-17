// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import _ "embed"

//go:embed "charts.yaml"
var chartTemplateYAML string

// The first valid response selects the optional charts for the life of the job.
// Workers and the scoreboard are always available, even without ExtendedStatus.
type chartSelection struct {
	connections bool
	async       bool
	extended    bool
}

func newChartSelection(s *serverStatus) *chartSelection {
	return &chartSelection{
		connections: s.ConnsTotal != nil,
		async:       s.ConnsAsyncKeepAlive != nil,
		extended:    s.TotalAccesses != nil,
	}
}
