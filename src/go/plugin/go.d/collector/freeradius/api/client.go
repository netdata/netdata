// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2869"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

type Config struct {
	Address string
	Port    int
	Secret  string
	Timeout time.Duration
}

type Client struct {
	address string
	secret  []byte
	timeout time.Duration
	radius  *radius.Client
}

func New(conf Config) *Client {
	return &Client{
		address: net.JoinHostPort(conf.Address, strconv.Itoa(conf.Port)),
		secret:  []byte(conf.Secret),
		timeout: conf.Timeout,
		radius:  &radius.Client{Retry: time.Second, MaxPacketErrors: 10},
	}
}

// Status requests the statistics of the server. The errors with a known cause carry a public message: a job that takes
// its secret from a secret reference logs only this message.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	req, err := newStatusRequest(c.secret)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	resp, err := c.exchange(ctx, req)
	if err != nil {
		return nil, err
	}

	status, err := decodeStatus(resp)
	if err != nil {
		return nil, dyncfg.NewPublicError(err.Error(), err)
	}
	return status, nil
}

func (c *Client) exchange(ctx context.Context, req *radius.Packet) (*radius.Packet, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.radius.Exchange(reqCtx, req, c.address)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, c.explainExchangeError(err)
	}

	if resp.Code != radius.CodeAccessAccept {
		err := fmt.Errorf(
			"the server answered the status request with %s, expected %s",
			resp.Code,
			radius.CodeAccessAccept,
		)
		return nil, dyncfg.NewPublicError(err.Error(), err)
	}
	return resp, nil
}

func (c *Client) explainExchangeError(err error) error {
	var message string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		noResponse := dyncfg.NewPublicError("no response to the status request", err)
		return fmt.Errorf("%w from %s within %s", noResponse, c.address, c.timeout)
	case errors.Is(err, syscall.ECONNREFUSED):
		message = "the status request failed: connection refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		message = "the status request failed: the server is unreachable"
	case isDNSError(err):
		message = "the status request failed: cannot resolve the host name"
	default:
		return fmt.Errorf("the status request failed: %w", err)
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}

func isDNSError(err error) bool {
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

// newStatusRequest returns a Status-Server packet that asks for all statistics.
// https://wiki.freeradius.org/config/Status#status-of-freeradius-server
func newStatusRequest(secret []byte) (*radius.Packet, error) {
	packet := radius.New(radius.CodeStatusServer, secret)
	if err := FreeRADIUSStatisticsType_Set(packet, FreeRADIUSStatisticsType_Value_All); err != nil {
		return nil, err
	}
	if err := signPacket(packet); err != nil {
		return nil, err
	}
	return packet, nil
}

// signPacket adds the Message-Authenticator: the HMAC-MD5 of the packet with this attribute set to zeros (RFC 2869,
// section 5.14). The server drops status requests without it.
func signPacket(packet *radius.Packet) error {
	if err := rfc2869.MessageAuthenticator_Set(packet, make([]byte, md5.Size)); err != nil {
		return err
	}
	data, err := packet.Encode()
	if err != nil {
		return err
	}
	mac := hmac.New(md5.New, packet.Secret)
	mac.Write(data)
	return rfc2869.MessageAuthenticator_Set(packet, mac.Sum(nil))
}
