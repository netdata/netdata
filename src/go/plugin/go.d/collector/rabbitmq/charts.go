// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	_ "embed"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// RabbitMQ names that share a chart ID must not contribute to the same counters.
// Match chartengine's required label order and empty component handling.
var chartNameReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func instanceKey(identity []metrix.Label) string {
	parts := make([]string, len(identity))
	hasValue := false
	for i, label := range identity {
		part := chartNameReplacer.Replace(label.Value)
		if strings.TrimSpace(part) == "" {
			part = "empty"
		} else {
			hasValue = true
		}
		parts[i] = part
	}
	if !hasValue {
		return ""
	}
	return strings.Join(parts, "_")
}
