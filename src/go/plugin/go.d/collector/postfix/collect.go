// SPDX-License-Identifier: GPL-3.0-or-later

package postfix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type postqueueStats struct {
	sizeKiB  int64
	requests int64
}

func (c *Collector) queryPostqueue(ctx context.Context) (postqueueStats, error) {
	out, err := c.exec.list(ctx)
	if err != nil {
		return postqueueStats{}, fmt.Errorf("run postqueue -p: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return postqueueStats{}, err
	}
	return parsePostqueueOutput(out)
}

func parsePostqueueOutput(out []byte) (postqueueStats, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return postqueueStats{}, errors.New("empty postqueue output")
	}

	// Only the last non-empty line is needed. Never include queue entries in errors.
	start := bytes.LastIndexByte(out, '\n') + 1
	lastLine := strings.TrimSpace(string(out[start:]))
	if lastLine == "Mail queue is empty" {
		return postqueueStats{}, nil
	}

	// -- 3 Kbytes in 3 Requests.
	parts := strings.Fields(lastLine)
	if len(parts) < 5 {
		return postqueueStats{}, errors.New("unexpected postqueue summary")
	}

	size, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return postqueueStats{}, errors.New("invalid size in postqueue summary")
	}
	requests, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil {
		return postqueueStats{}, errors.New("invalid request count in postqueue summary")
	}

	return postqueueStats{
		sizeKiB:  size,
		requests: requests,
	}, nil
}
