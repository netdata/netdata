// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"bytes"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// maxReplySize limits a reply, in bytes. uWSGI describes each thread or async core of each worker in about 250 bytes,
// and adds the variables of the request that it handles.
const maxReplySize = 32 << 20

// statsClient reads from the uWSGI Stats Server, which sends a reply to each connection and closes it.
type statsClient struct {
	config socket.Config
}

func newStatsClient(cfg Config) *statsClient {
	return &statsClient{
		config: socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		},
	}
}

func (c *statsClient) readReply() ([]byte, error) {
	var reply bytes.Buffer

	err := socket.ConnectAndRead(c.config, func(line []byte) (bool, error) {
		if reply.Len()+len(line) > maxReplySize {
			return false, fmt.Errorf("the reply is larger than %d MiB", maxReplySize>>20)
		}
		reply.Write(line)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	return reply.Bytes(), nil
}
