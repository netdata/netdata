// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"encoding/json"
	"strings"
)

type jmxBeans struct {
	jvm              json.RawMessage
	rpc              json.RawMessage
	fsNameSystem     json.RawMessage
	fsDatasetState   json.RawMessage
	dataNodeActivity json.RawMessage
}

func (b jmxBeans) processName() string {
	var jvm struct {
		ProcessName string `json:"tag.ProcessName"`
	}
	if err := json.Unmarshal(b.jvm, &jvm); err != nil {
		return ""
	}
	return jvm.ProcessName
}

// Keep the first bean of each kind, even when the daemon exposes several RPC ports.
func selectBeans(beans []json.RawMessage) jmxBeans {
	var selected jmxBeans
	for _, data := range beans {
		var header struct {
			ModelerType string `json:"modelerType"`
		}
		if err := json.Unmarshal(data, &header); err != nil {
			continue
		}
		switch {
		case header.ModelerType == "JvmMetrics" && selected.jvm == nil:
			selected.jvm = data
		case strings.HasPrefix(header.ModelerType, "RpcActivityForPort") && selected.rpc == nil:
			selected.rpc = data
		case header.ModelerType == "FSNamesystem" && selected.fsNameSystem == nil:
			selected.fsNameSystem = data
		case header.ModelerType == "FSDatasetState" && selected.fsDatasetState == nil:
			selected.fsDatasetState = data
		case strings.HasPrefix(header.ModelerType, "DataNodeActivity") && selected.dataNodeActivity == nil:
			selected.dataNodeActivity = data
		}
	}
	return selected
}
