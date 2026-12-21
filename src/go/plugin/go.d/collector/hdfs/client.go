// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// fetchJMX requests the beans of the JMX servlet at url and keeps the first bean of each kind it uses.
func (c *Collector) fetchJMX(ctx context.Context) (jmxBeans, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return jmxBeans{}, fmt.Errorf("create JMX request: %w", err)
	}
	var resp struct {
		Beans []json.RawMessage
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		return jmxBeans{}, fmt.Errorf("request JMX: %w", err)
	}
	if len(resp.Beans) == 0 {
		return jmxBeans{}, fmt.Errorf("'%s' returned no JMX beans", req.URL.Redacted())
	}
	return selectBeans(resp.Beans), nil
}

// selectBeans keeps the first bean of each kind, even when the daemon exposes several RPC ports.
func selectBeans(beans []json.RawMessage) jmxBeans {
	var selected jmxBeans
	for _, data := range beans {
		var header struct {
			ModelerType string `json:"modelerType"`
		}
		if err := json.Unmarshal(data, &header); err != nil {
			continue
		}
		kind := header.ModelerType
		switch {
		case kind == "JvmMetrics" && selected.jvm == nil:
			selected.jvm = data
		case strings.HasPrefix(kind, "RpcActivityForPort") && selected.rpcActivity == nil:
			selected.rpcActivity = data
		case kind == "FSNamesystem" && selected.fsNamesystem == nil:
			selected.fsNamesystem = data
		case kind == "FSDatasetState" && selected.fsDatasetState == nil:
			selected.fsDatasetState = data
		case strings.HasPrefix(kind, "DataNodeActivity") && selected.dataNodeActivity == nil:
			selected.dataNodeActivity = data
		}
	}
	return selected
}
