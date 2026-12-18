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
}

func newNISClient(cfg Config) apcupsdClient {
	return &nisClient{
		address: cfg.Address,
		timeout: cfg.Timeout.Duration(),
	}
}

// nisClient opens a new TCP connection for every request, as apcaccess does. apcupsd closes a connection that
// waits more than 15 seconds for the next request, so a connection kept between collections would fail at longer
// collection intervals.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/lib/apclibnis.c#L76
type nisClient struct {
	address string
	timeout time.Duration
}

func (c *nisClient) status() ([]byte, error) {
	conn, err := net.DialTimeout("tcp", c.address, c.timeout)
	if err != nil {
		return nil, fmt.Errorf("connect to apcupsd: %w", err)
	}
	defer func() { _ = conn.Close() }()

	resp, err := c.request(conn, "status")
	if err != nil {
		return nil, fmt.Errorf("request apcupsd status: %w", err)
	}

	return resp, nil
}

func (c *nisClient) request(conn net.Conn, cmd string) ([]byte, error) {
	if err := c.send(conn, cmd); err != nil {
		return nil, err
	}
	return c.receive(conn)
}

// send writes one message: its length as a 16-bit big-endian integer, then the text.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/lib/apclibnis.c#L153
func (c *nisClient) send(conn net.Conn, cmd string) error {
	msg := binary.BigEndian.AppendUint16(nil, uint16(len(cmd)))
	msg = append(msg, cmd...)

	if err := conn.SetWriteDeadline(c.deadline()); err != nil {
		return err
	}
	_, err := conn.Write(msg)

	return err
}

// receive reads messages, each one line of the reply, until an empty message ends the reply.
// https://github.com/therealbstern/apcupsd/blob/224d19d5faa508d04267f6135fe53d50800550de/src/apcnis.c#L54
func (c *nisClient) receive(conn net.Conn) ([]byte, error) {
	var buf bytes.Buffer
	header := make([]byte, 2)

	for {
		if err := conn.SetReadDeadline(c.deadline()); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(conn, header); err != nil {
			return nil, err
		}

		length := binary.BigEndian.Uint16(header)
		if length == 0 {
			return buf.Bytes(), nil
		}

		if err := conn.SetReadDeadline(c.deadline()); err != nil {
			return nil, err
		}
		if _, err := io.CopyN(&buf, conn, int64(length)); err != nil {
			return nil, err
		}
	}
}

func (c *nisClient) deadline() time.Time {
	return time.Now().Add(c.timeout)
}
