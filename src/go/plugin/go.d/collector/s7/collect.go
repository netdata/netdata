// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

type cpuStatus int

const (
	cpuUnknown cpuStatus = iota
	cpuRunning
	cpuStopped
)

type reading struct {
	plctag.Poll
	cpu cpuStatus
}

// poll reads the CPU status and every tag once, one request at a time. The error is the first problem found; the
// result is valid with it, unless the context is canceled.
func (c *Collector) poll(ctx context.Context) (result reading, _ error) {
	started := time.Now()
	result.Values = make(map[int]float64, len(c.Tags))
	defer func() { result.Duration = time.Since(started) }()

	reused := c.connected
	if err := c.connect(ctx); err != nil {
		return result, err
	}

	request := func(send func() error) error {
		if err := c.pause(ctx, result.Requests); err != nil {
			return err
		}
		result.Requests++
		err := send()
		if err == nil || !reused || result.Requests > 1 || !isStaleConnection(err) {
			return err
		}
		// Controllers close connections that stay idle between polls. That is no failure, so try a new one.
		c.disconnect()
		if err := c.connect(ctx); err != nil {
			return err
		}
		result.Requests++
		return send()
	}

	if !c.noCPUStatus {
		var running bool
		err := request(func() (err error) {
			running, err = c.client.Running()
			return err
		})
		switch {
		case err == nil && running:
			result.cpu = cpuRunning
		case err == nil:
			result.cpu = cpuStopped
		case ctx.Err() != nil || !c.connected || isConnectionError(err):
			c.disconnect()
			return result, fmt.Errorf("read CPU status: %w", err)
		default:
			// S7-1200 and S7-1500 may refuse it. The tags can still be read.
			c.Debugf("the controller does not report its CPU status: %v", err)
			c.noCPUStatus = true
		}
	}

	var firstErr error
	var done []block // what to request in the next poll
	queue := slices.Clone(c.blocks)
	defer func() { c.blocks = append(done, queue...) }()

	for len(queue) > 0 {
		blk := queue[0]
		data := make([]byte, blk.size)
		err := request(func() error { return c.client.Read(blk.area, blk.db, blk.start, data) })
		if err == nil {
			for _, tag := range blk.tags {
				result.Values[tag.index] = decode(data[tag.address.start-blk.start:], tag.typeName, tag.address.bit)
			}
			done, queue = append(done, blk), queue[1:]
			continue
		}
		if ctx.Err() != nil || !c.connected || isConnectionError(err) {
			c.disconnect()
			return result, fmt.Errorf("read %s: %w", blk, err)
		}
		if len(blk.tags) > 1 {
			queue = append(blk.split(), queue[1:]...)
			continue
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("read %s: %w", blk, err)
		}
		done, queue = append(done, blk), queue[1:]
	}

	result.Online = true
	if len(result.Values) == 0 && result.cpu == cpuUnknown {
		// Nothing was understood. Start the next poll on a new connection, in case this one is out of step.
		c.disconnect()
	}
	return result, firstErr
}

// pause leaves the controller time for its own work between two requests.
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

func (c *Collector) connect(ctx context.Context) error {
	if c.connected {
		return nil
	}
	if err := c.client.Connect(ctx); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	c.connected = true
	c.noCPUStatus = false
	return nil
}

func (c *Collector) disconnect() {
	if c.connected {
		_ = c.client.Close()
		c.connected = false
	}
}

func (b block) String() string {
	name := map[area]string{areaDB: fmt.Sprintf("DB%d", b.db), areaInput: "inputs", areaOutput: "outputs", areaMerker: "memory bits"}[b.area]
	return fmt.Sprintf("%s bytes %d-%d", name, b.start, b.start+b.size-1)
}
