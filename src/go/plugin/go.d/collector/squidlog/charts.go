// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import _ "embed"

//go:embed charts.yaml
var chartsYAML string

func (c *Collector) ChartTemplateYAML() string { return chartsYAML }
