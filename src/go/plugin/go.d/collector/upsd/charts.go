// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import _ "embed"

//go:embed "charts.yaml"
var chartTemplate string

func (c *Collector) ChartTemplateYAML() string { return chartTemplate }
