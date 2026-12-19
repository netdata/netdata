// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	_ "embed"
	"strings"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// Match chartengine's instance suffix for a dmsetup name (a single field).
var deviceChartSuffix = strings.NewReplacer(".", "_", "\\", "_", "'", "")
