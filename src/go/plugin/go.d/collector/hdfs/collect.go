// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// detectRole reads the node role from one JMX response and requires at least one usable bean group in it.
func (c *Collector) detectRole(ctx context.Context) (nodeRole, error) {
	beans, err := c.fetchJMX(ctx)
	if err != nil {
		return "", err
	}
	role, err := beans.role()
	if err != nil {
		return "", err
	}
	if _, err := c.decodeSample(beans, role); err != nil {
		return "", err
	}
	return role, nil
}

func (c *Collector) collect(ctx context.Context) error {
	beans, err := c.fetchJMX(ctx)
	if err != nil {
		return err
	}
	sample, err := c.decodeSample(beans, c.role)
	if err != nil {
		return err
	}
	return c.metrics.write(sample)
}

// role reads the node role from the JvmMetrics bean. Only that bean carries a meaningful tag.ProcessName.
func (b jmxBeans) role() (nodeRole, error) {
	if b.jvm == nil {
		return "", errors.New("the JMX response has no JvmMetrics bean")
	}
	var jvm struct {
		ProcessName string `json:"tag.ProcessName"`
	}
	if err := json.Unmarshal(b.jvm, &jvm); err != nil || jvm.ProcessName == "" {
		return "", errors.New("the JvmMetrics bean has no process name (tag.ProcessName)")
	}
	role := nodeRole(jvm.ProcessName)
	if role != roleNameNode && role != roleDataNode {
		return "", fmt.Errorf("the JMX endpoint belongs to a '%s' process, not a NameNode or DataNode", role)
	}
	return role, nil
}

// decodeSample decodes the bean groups of the role. A malformed bean is skipped with a warning; the sample fails
// only when no group is usable.
func (c *Collector) decodeSample(beans jmxBeans, role nodeRole) (jmxSample, error) {
	var s jmxSample
	s.jvm = decodeBean[jvmBean](c, "JvmMetrics", beans.jvm)
	s.rpcActivity = decodeBean[rpcActivityBean](c, "RpcActivity", beans.rpcActivity)
	switch role {
	case roleNameNode:
		s.fsNamesystem = decodeBean[fsNamesystemBean](c, "FSNamesystem", beans.fsNamesystem)
	case roleDataNode:
		s.fsDatasetState = decodeBean[fsDatasetStateBean](c, "FSDatasetState", beans.fsDatasetState)
		s.dataNodeActivity = decodeBean[dataNodeActivityBean](c, "DataNodeActivity", beans.dataNodeActivity)
	}
	if s == (jmxSample{}) {
		return jmxSample{}, fmt.Errorf("the JMX response has no usable %s metrics", role)
	}
	return s, nil
}

func decodeBean[T any](c *Collector, name string, data json.RawMessage) *T {
	if data == nil {
		return nil
	}
	var bean T
	if err := json.Unmarshal(data, &bean); err != nil {
		c.Limit("hdfs:decode:"+name, 1, time.Hour).Warningf("skipping malformed %s bean: %v", name, err)
		return nil
	}
	return &bean
}
