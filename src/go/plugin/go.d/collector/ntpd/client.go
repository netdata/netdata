// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"maps"
	"net"
	"slices"
	"time"

	"github.com/facebook/time/ntp/control"
)

// ntpdClient reads ntpd variables with NTP control messages (mode 6), the protocol of ntpq.
type ntpdClient interface {
	// systemVariables returns the variables of the daemon itself, which `ntpq -c readvar` shows.
	systemVariables() (map[string]string, error)
	// associations returns the IDs of the daemon's associations, its servers, peers and reference clocks, in
	// ascending order.
	associations() ([]uint16, error)
	// peerVariables returns the variables of one association.
	peerVariables(assocID uint16) (map[string]string, error)
	close()
}

func newControlClient(cfg Config) (ntpdClient, error) {
	conn, err := net.DialTimeout("udp", cfg.Address, cfg.Timeout.Duration())
	if err != nil {
		return nil, err
	}

	client := &controlClient{
		conn:    conn,
		timeout: cfg.Timeout.Duration(),
		ntp: &control.NTPClient{
			Connection: conn,
		},
	}

	return client, nil
}

type controlClient struct {
	conn    net.Conn
	timeout time.Duration
	ntp     *control.NTPClient
}

func (c *controlClient) systemVariables() (map[string]string, error) {
	// Association ID 0 addresses the system variables.
	return c.peerVariables(0)
}

func (c *controlClient) associations() ([]uint16, error) {
	resp, err := c.query(control.OpReadStatus, 0)
	if err != nil {
		return nil, err
	}

	statuses, err := resp.GetAssociations()
	if err != nil {
		return nil, err
	}

	return slices.Sorted(maps.Keys(statuses)), nil
}

func (c *controlClient) peerVariables(assocID uint16) (map[string]string, error) {
	resp, err := c.query(control.OpReadVariables, assocID)
	if err != nil {
		return nil, err
	}

	return resp.GetAssociationInfo()
}

func (c *controlClient) query(op uint8, assocID uint16) (*control.NTPControlMsg, error) {
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
	}

	return c.ntp.Communicate(&control.NTPControlMsgHead{
		VnMode:        control.MakeVnMode(2, control.Mode),
		REMOp:         op,
		AssociationID: assocID,
	})
}

func (c *controlClient) close() {
	_ = c.conn.Close()
}
