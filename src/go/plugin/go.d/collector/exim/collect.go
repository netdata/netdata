// SPDX-License-Identifier: GPL-3.0-or-later

package exim

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strconv"
)

func (c *Collector) queueLength(ctx context.Context) (int64, error) {
	// RunNDSudo has its own timeout and does not take a context.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	resp, err := c.exec.countMessagesInQueue()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err != nil {
		return 0, fmt.Errorf("count messages in Exim queue: %w", err)
	}

	// Only the first line is the count. Keep the line limit of the original scanner.
	line, _, _ := bytes.Cut(resp, []byte{'\n'})
	if len(line) >= bufio.MaxScanTokenSize {
		return 0, fmt.Errorf("read Exim queue length: %w", bufio.ErrTooLong)
	}
	emails, err := strconv.ParseInt(string(bytes.TrimSpace(line)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse Exim queue length: %w", err)
	}
	return emails, nil
}
