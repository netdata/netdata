// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	dataNodeType = "DataNode"
	nameNodeType = "NameNode"
)

func (c *Collector) fetchJMX(ctx context.Context) (jmxBeans, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return jmxBeans{}, fmt.Errorf("create JMX request: %w", err)
	}
	var resp struct {
		Beans []json.RawMessage
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		return jmxBeans{}, fmt.Errorf("fetch JMX metrics: %w", err)
	}
	if len(resp.Beans) == 0 {
		return jmxBeans{}, errors.New("empty JMX response")
	}
	return selectBeans(resp.Beans), nil
}

func (c *Collector) decodeMetrics(beans jmxBeans, nodeType string) (sample, error) {
	var s sample
	s.jvm = decodeBean[jvmMetrics](c, "JvmMetrics", beans.jvm)
	s.rpc = decodeBean[rpcActivityMetrics](c, "RpcActivity", beans.rpc)
	switch nodeType {
	case nameNodeType:
		s.fs = decodeBean[fsNameSystemMetrics](c, "FSNamesystem", beans.fsNameSystem)
	case dataNodeType:
		s.dataset = decodeBean[fsDatasetStateMetrics](c, "FSDatasetState", beans.fsDatasetState)
		s.activity = decodeBean[dataNodeActivityMetrics](c, "DataNodeActivity", beans.dataNodeActivity)
	}
	if s == (sample{}) {
		return sample{}, errors.New("no usable HDFS metrics in JMX response")
	}
	return s, nil
}

func decodeBean[T any](c *Collector, name string, data json.RawMessage) *T {
	if data == nil {
		return nil
	}
	var bean T
	if err := json.Unmarshal(data, &bean); err != nil {
		c.Limit("hdfs:"+name, 1, time.Hour).Warningf("skipping malformed %s bean: %v", name, err)
		return nil
	}
	return &bean
}
