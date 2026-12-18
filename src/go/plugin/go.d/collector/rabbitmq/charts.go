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
// Match the required first label and named optional suffixes in charts.yaml.
var chartNameReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func instanceKey(identity []metrix.Label) string {
	key := chartNameReplacer.Replace(identity[0].Value)
	for _, label := range identity[1:] {
		if strings.TrimSpace(label.Value) == "" {
			continue
		}
		if key == "" {
			key = "empty"
		}
		value := chartNameReplacer.Replace(label.Value)
		if value == "" {
			value = "empty"
		}
		key += "_" + label.Key + "_" + value
	}
	return key
}
