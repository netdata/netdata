// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	modbuslib "github.com/simonvetter/modbus"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

// poll reads every tag once, one request at a time. The error is the first problem found; the result is valid with
// it. The error of a canceled context is the only one that makes the result unusable.
func (c *Collector) poll(ctx context.Context) (result plctag.Poll, _ error) {
	started := time.Now()
	result.Values = make(map[int]float64, len(c.Tags))
	defer func() { result.Duration = time.Since(started) }()

	reused := c.connected
	if err := c.connect(); err != nil {
		return result, err
	}

	var firstErr error
	var done []block // what to request in the next poll
	queue := slices.Clone(c.blocks)
	defer func() { c.blocks = append(done, queue...) }()

	for len(queue) > 0 {
		blk := queue[0]
		if err := c.pause(ctx, result.Requests); err != nil {
			return result, err
		}

		result.Requests++
		values, err := c.read(blk)
		if err != nil && reused && result.Requests == 1 && isStaleConnection(err) {
			// Devices close connections that stay idle between polls. That is no failure, so try a new one.
			c.disconnect()
			if err := c.connect(); err != nil {
				return result, err
			}
			result.Requests++
			values, err = c.read(blk)
		}

		if err == nil {
			maps.Copy(result.Values, values)
			done, queue = append(done, blk), queue[1:]
			continue
		}

		kind := classify(err)
		if kind == failureTag && len(blk.tags) > 1 && !errors.Is(err, modbuslib.ErrIllegalFunction) {
			queue = append(blk.split(), queue[1:]...)
			continue
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("read %s %d-%d: %w", blk.table, blk.start, blk.start+blk.count-1, err)
		}
		switch kind {
		case failureTag:
			done, queue = append(done, blk), queue[1:]
		case failureBusy:
			result.Online = true
			return result, firstErr
		case failureOffline:
			return result, firstErr
		default:
			c.disconnect()
			return result, firstErr
		}
	}
	result.Online = true
	return result, firstErr
}

// isStaleConnection excludes a timeout: a device that is slow to answer must not get the same request twice.
func isStaleConnection(err error) bool {
	return classify(err) == failureConnection && !errors.Is(err, modbuslib.ErrRequestTimedOut)
}

// pause leaves the device time for its own work between two requests.
func (c *Collector) pause(ctx context.Context, request int) error {
	if request == 0 || c.RequestDelay.Duration() == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(c.RequestDelay.Duration())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Collector) connect() error {
	if c.connected {
		return nil
	}
	if err := c.client.Open(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	if err := c.client.SetUnitId(uint8(c.UnitID)); err != nil {
		_ = c.client.Close()
		return fmt.Errorf("set unit ID: %w", err)
	}
	c.connected = true
	return nil
}

func (c *Collector) disconnect() {
	if c.connected {
		_ = c.client.Close()
		c.connected = false
	}
}

func (c *Collector) read(blk block) (map[int]float64, error) {
	values := make(map[int]float64, len(blk.tags))
	start, count := uint16(blk.start), uint16(blk.count)

	switch blk.table {
	case tableCoil, tableDiscrete:
		read := c.client.ReadCoils
		if blk.table == tableDiscrete {
			read = c.client.ReadDiscreteInputs
		}
		bits, err := read(start, count)
		if err != nil {
			return nil, err
		}
		if len(bits) < blk.count {
			return nil, modbuslib.ErrShortFrame
		}
		for _, tag := range blk.tags {
			values[tag.index] = boolValue(bits[tag.offset])
		}
	default:
		table := modbuslib.HOLDING_REGISTER
		if blk.table == tableInput {
			table = modbuslib.INPUT_REGISTER
		}
		data, err := c.client.ReadRawBytes(start, count*2, table)
		if err != nil {
			return nil, err
		}
		if len(data) < blk.count*2 {
			return nil, modbuslib.ErrShortFrame
		}
		for _, tag := range blk.tags {
			data := data[tag.offset*2:]
			if tag.config.valueType() == typeBool {
				word := uint16(decode(data[:2], "uint16", c.ByteOrder))
				values[tag.index] = boolValue(word>>*tag.config.Bit&1 == 1)
				continue
			}
			size := registerCount[tag.config.valueType()] * 2
			values[tag.index] = decode(data[:size], tag.config.valueType(), c.ByteOrder)
		}
	}
	return values, nil
}

func boolValue(on bool) float64 {
	if on {
		return 1
	}
	return 0
}
