// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import _ "embed"

//go:embed "charts.yaml"
var chartTemplateYAML string
