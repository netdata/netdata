// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

// serverNodes are read before the tags. A server may leave out all but the first.
var serverNodes = []uint32{
	id.Server_ServerStatus_State,
	id.Server_ServiceLevel,
	id.Server_ServerDiagnostics_ServerDiagnosticsSummary_CurrentSessionCount,
	id.Server_ServerDiagnostics_ServerDiagnosticsSummary_SecurityRejectedSessionCount,
	id.Server_ServerDiagnostics_ServerDiagnosticsSummary_RejectedSessionCount,
}

type reading struct {
	plctag.Poll
	server      map[uint32]float64
	certExpires time.Time
}

// poll reads every tag once. The error is the first problem found; the result is valid with it, unless the context is
// canceled.
func (c *Collector) poll(ctx context.Context) (result reading, _ error) {
	started := time.Now()
	result.Values = make(map[int]float64, len(c.Tags))
	result.server = make(map[uint32]float64, len(serverNodes))
	defer func() { result.Duration = time.Since(started) }()

	reused := c.conn != nil
	values, err := c.readAll(ctx, &result)
	if err != nil && reused && ctx.Err() == nil && !isTimeout(err) {
		// Servers drop sessions when they restart or when a session outlives its lifetime.
		values, err = c.readAll(ctx, &result)
	}
	if err != nil {
		return result, err
	}

	result.Online = true
	result.certExpires = c.conn.certExpires
	for i, node := range serverNodes {
		if v, ok := numericValue(values[i]); ok {
			result.server[node] = v
		}
	}
	var firstErr error
	for i, value := range values[len(serverNodes):] {
		v, ok := numericValue(value)
		if ok {
			result.Values[i] = v
			continue
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("tag %q (%s): %s", c.Tags[i].Name, c.Tags[i].NodeID, describeValue(value))
		}
	}
	return result, firstErr
}

func (c *Collector) readAll(ctx context.Context, result *reading) ([]*ua.DataValue, error) {
	if c.conn == nil {
		conn, err := c.connect(ctx)
		if err != nil {
			return nil, err
		}
		c.conn = conn
	}

	nodes := make([]*ua.NodeID, 0, len(serverNodes)+len(c.conn.nodes))
	for _, node := range serverNodes {
		nodes = append(nodes, ua.NewNumericNodeID(0, node))
	}
	nodes = append(nodes, c.conn.nodes...)

	values := make([]*ua.DataValue, 0, len(nodes))
	for len(values) < len(nodes) {
		rest := nodes[len(values):]
		batch := rest[:min(len(rest), c.conn.batch)]

		result.Requests++
		// A value that the server read within the last interval is recent enough. The server then does not have to
		// ask the controller again on behalf of Netdata.
		res, err := c.conn.client.Read(ctx, readRequest(c.UpdateEvery, batch))
		if err != nil {
			if isTooLarge(err) && len(batch) > 1 {
				c.conn.batch = len(batch) / 2
				continue
			}
			c.disconnect()
			return nil, fmt.Errorf("read: %w", err)
		}
		if len(res.Results) != len(batch) {
			c.disconnect()
			return nil, fmt.Errorf("read: %d results for %d nodes", len(res.Results), len(batch))
		}
		values = append(values, res.Results...)
	}
	return values, nil
}

func (c *Collector) disconnect() {
	if c.conn != nil {
		c.conn.close()
		c.conn = nil
	}
}

func readRequest(maxAgeSeconds int, nodes []*ua.NodeID) *ua.ReadRequest {
	req := &ua.ReadRequest{
		MaxAge:             float64(maxAgeSeconds) * 1000,
		TimestampsToReturn: ua.TimestampsToReturnNeither,
	}
	for _, node := range nodes {
		req.NodesToRead = append(req.NodesToRead, &ua.ReadValueID{
			NodeID:      node,
			AttributeID: ua.AttributeIDValue,
		})
	}
	return req
}

// isBad tells good and uncertain values, which are usable, from bad ones by the severity bits of the status code (OPC
// UA Part 4, 7.39).
func isBad(status ua.StatusCode) bool { return uint32(status)>>31 == 1 }

func numericValue(dv *ua.DataValue) (float64, bool) {
	if dv == nil || dv.Value == nil || isBad(dv.Status) {
		return 0, false
	}
	switch v := dv.Value.Value().(type) {
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case int8:
		return float64(v), true
	case uint8:
		return float64(v), true
	case int16:
		return float64(v), true
	case uint16:
		return float64(v), true
	case int32:
		return float64(v), true
	case uint32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint64:
		return float64(v), true
	case float32:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

func describeValue(dv *ua.DataValue) string {
	switch {
	case dv == nil:
		return "no value"
	case isBad(dv.Status):
		return dv.Status.Error()
	case dv.Value == nil || dv.Value.Value() == nil:
		return "no value"
	}
	return fmt.Sprintf("not a single number or boolean, but %T", dv.Value.Value())
}

func isTooLarge(err error) bool {
	return errors.Is(err, ua.StatusBadTooManyOperations) ||
		errors.Is(err, ua.StatusBadEncodingLimitsExceeded) ||
		errors.Is(err, ua.StatusBadResponseTooLarge) ||
		errors.Is(err, ua.StatusBadRequestTooLarge)
}

func isTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ua.StatusBadTimeout)
}
