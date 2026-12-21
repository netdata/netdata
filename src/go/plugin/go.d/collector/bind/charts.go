// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	_ "embed"
	"net/url"
	"strings"
)

//go:embed charts.yaml
var chartTemplateYAML string

// The chart engine replaces dots and spaces with underscores in instance IDs.
// Escape view names after filtering so e.g. office.lan and office_lan stay distinct.
func viewLabel(name string) string {
	return strings.ReplaceAll(url.PathEscape(name), ".", "%2E")
}
