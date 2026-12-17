// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import _ "embed"

//go:embed "charts.yaml"
var chartTemplateYAML string

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}
