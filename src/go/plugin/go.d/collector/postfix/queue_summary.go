// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"bytes"
	"errors"
	"fmt"
)

// queueSummary holds the totals of all messages in the queue.
type queueSummary struct {
	emails  uint64
	sizeKiB uint64
}

var errNoQueueSummary = errors.New("the postqueue output does not end with a queue summary")

// parseQueueSummary reads the last line of the `postqueue -p` output, which is one of:
//
//	-- 30 Kbytes in 2 Requests.
//	Mail queue is empty
//
// The lines before it list every message with its sender and recipients, so an error must not quote the output.
func parseQueueSummary(output []byte) (queueSummary, error) {
	output = bytes.TrimSpace(output)
	line := string(output[bytes.LastIndexByte(output, '\n')+1:])

	if line == "Mail queue is empty" {
		return queueSummary{}, nil
	}

	var queue queueSummary
	if _, err := fmt.Sscanf(line, "-- %d Kbytes in %d Request", &queue.sizeKiB, &queue.emails); err != nil {
		return queueSummary{}, errNoQueueSummary
	}
	return queue, nil
}
