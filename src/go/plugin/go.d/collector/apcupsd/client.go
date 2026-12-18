// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"
)

// apcupsdClient requests status reports from the apcupsd network information server.
type apcupsdClient interface {
	// status returns the lines of the daemon's status report.
	status() ([]byte, error)
	// close closes the connection, if any. The next status call opens a new one.
	close()
}

func newNISClient(cfg Config) apcupsdClient {
	return &nisClient{
		address: cfg.Address,
		timeout: cfg.Timeout.Duration(),
	}
}

// nisClient keeps one TCP connection to the daemon between requests. A failed request closes it.
type nisClient struct {
	address string
	timeout time.Duration
	conn    net.Conn
}

func (c *nisClient) status() ([]byte, error) {
	if c.conn == nil {
		conn, err := net.DialTimeout("tcp", c.address, c.timeout)
		if err != nil {
			return nil, fmt.Errorf("connect to apcupsd: %w", err)
		}
		c.conn = conn
	}

	resp, err := c.request("status")
	if err != nil {
		c.close()
		return nil, fmt.Errorf("request apcupsd status: %w", err)
	}

	return resp, nil
}

func (c *nisClient) close() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

func (c *nisClient) request(cmd string) ([]byte, error) {
	if err := c.send(cmd); err != nil {
		return nil, err
	}
	return c.receive()
}

// send writes one message: its length as a 16-bit big-endian integer, then the text.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/lib/apclibnis.c#L153
func (c *nisClient) send(cmd string) error {
	msg := binary.BigEndian.AppendUint16(nil, uint16(len(cmd)))
	msg = append(msg, cmd...)

	if err := c.conn.SetWriteDeadline(c.deadline()); err != nil {
		return err
	}
	_, err := c.conn.Write(msg)

	return err
}

// receive reads messages, each one line of the reply, until an empty message ends the reply.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/apcnis.c#L54
func (c *nisClient) receive() ([]byte, error) {
	var buf bytes.Buffer
	header := make([]byte, 2)

	for {
		if err := c.conn.SetReadDeadline(c.deadline()); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(c.conn, header); err != nil {
			return nil, err
		}

		length := binary.BigEndian.Uint16(header)
		if length == 0 {
			return buf.Bytes(), nil
		}

		if err := c.conn.SetReadDeadline(c.deadline()); err != nil {
			return nil, err
		}
		if _, err := io.CopyN(&buf, c.conn, int64(length)); err != nil {
			return nil, err
		}
	}
}

func (c *nisClient) deadline() time.Time {
	return time.Now().Add(c.timeout)
}
