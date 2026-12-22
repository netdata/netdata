// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	_ "embed"
	"strings"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

//go:embed charts.yaml
var chartTemplateYAML string

// Pool names are both chart labels and instance IDs. Normalize backslashes as the Agent does
// before chartengine can turn them into underscores and combine distinct pools.
func poolChartIdentity(name string) (label, id string) {
	label = netdataapi.SanitizeWireValue(name)
	id = strings.ReplaceAll(label, " ", "_")
	id = strings.ReplaceAll(id, ".", "_")
	return label, id
}

func invalidPoolSpace(r rune) bool {
	return r != ' ' && unicode.IsSpace(r)
}
