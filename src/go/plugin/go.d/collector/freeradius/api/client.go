// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"fmt"
	"net"
	"strconv"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2869"
)

type Status struct {
	AccessRequests        int64
	AccessAccepts         int64
	AccessRejects         int64
	AccessChallenges      int64
	AuthResponses         int64
	AuthDuplicateRequests int64
	AuthMalformedRequests int64
	AuthInvalidRequests   int64
	AuthDroppedRequests   int64
	AuthUnknownTypes      int64

	AccountingRequests    int64
	AccountingResponses   int64
	AcctDuplicateRequests int64
	AcctMalformedRequests int64
	AcctInvalidRequests   int64
	AcctDroppedRequests   int64
	AcctUnknownTypes      int64

	ProxyAccessRequests        int64
	ProxyAccessAccepts         int64
	ProxyAccessRejects         int64
	ProxyAccessChallenges      int64
	ProxyAuthResponses         int64
	ProxyAuthDuplicateRequests int64
	ProxyAuthMalformedRequests int64
	ProxyAuthInvalidRequests   int64
	ProxyAuthDroppedRequests   int64
	ProxyAuthUnknownTypes      int64

	ProxyAccountingRequests    int64
	ProxyAccountingResponses   int64
	ProxyAcctDuplicateRequests int64
	ProxyAcctMalformedRequests int64
	ProxyAcctInvalidRequests   int64
	ProxyAcctDroppedRequests   int64
	ProxyAcctUnknownTypes      int64
}

type (
	radiusClient interface {
		Exchange(ctx context.Context, packet *radius.Packet, address string) (*radius.Packet, error)
	}
	Config struct {
		Address string
		Port    int
		Secret  string
		Timeout time.Duration
	}
	Client struct {
		address string
		secret  string
		timeout time.Duration
		radiusClient
	}
)

func New(conf Config) *Client {
	return &Client{
		address:      net.JoinHostPort(conf.Address, strconv.Itoa(conf.Port)),
		secret:       conf.Secret,
		timeout:      conf.Timeout,
		radiusClient: &radius.Client{Retry: time.Second, MaxPacketErrors: 10},
	}
}

func (c Client) Status(ctx context.Context) (*Status, error) {
	packet, err := newStatusServerPacket(c.secret)
	if err != nil {
		return nil, fmt.Errorf("error on creating StatusServer packet: %w", err)
	}

	resp, err := c.queryServer(ctx, packet)
	if err != nil {
		return nil, fmt.Errorf("error on request to '%s': %w", c.address, err)
	}

	return decodeResponse(resp), nil
}

func (c Client) queryServer(ctx context.Context, packet *radius.Packet) (*radius.Packet, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.Exchange(ctx, packet, c.address)
	if err != nil {
		return nil, err
	}

	if resp.Code != radius.CodeAccessAccept {
		return nil, fmt.Errorf("'%s' returned response code %d", c.address, resp.Code)
	}
	return resp, nil
}

func newStatusServerPacket(secret string) (*radius.Packet, error) {
	// https://wiki.freeradius.org/config/Status#status-of-freeradius-server
	packet := radius.New(radius.CodeStatusServer, []byte(secret))
	if err := FreeRADIUSStatisticsType_Set(packet, FreeRADIUSStatisticsType_Value_All); err != nil {
		return nil, err
	}
	if err := rfc2869.MessageAuthenticator_Set(packet, make([]byte, 16)); err != nil {
		return nil, err
	}
	hash := hmac.New(md5.New, packet.Secret)
	encode, err := packet.Encode()
	if err != nil {
		return nil, err
	}
	if _, err := hash.Write(encode); err != nil {
		return nil, err
	}
	if err := rfc2869.MessageAuthenticator_Set(packet, hash.Sum(nil)); err != nil {
		return nil, err
	}
	return packet, nil
}

func decodeResponse(resp *radius.Packet) *Status {
	return &Status{
		AccessRequests:             int64(FreeRADIUSTotalAccessRequests_Get(resp)),
		AccessAccepts:              int64(FreeRADIUSTotalAccessAccepts_Get(resp)),
		AccessRejects:              int64(FreeRADIUSTotalAccessRejects_Get(resp)),
		AccessChallenges:           int64(FreeRADIUSTotalAccessChallenges_Get(resp)),
		AuthResponses:              int64(FreeRADIUSTotalAuthResponses_Get(resp)),
		AuthDuplicateRequests:      int64(FreeRADIUSTotalAuthDuplicateRequests_Get(resp)),
		AuthMalformedRequests:      int64(FreeRADIUSTotalAuthMalformedRequests_Get(resp)),
		AuthInvalidRequests:        int64(FreeRADIUSTotalAuthInvalidRequests_Get(resp)),
		AuthDroppedRequests:        int64(FreeRADIUSTotalAuthDroppedRequests_Get(resp)),
		AuthUnknownTypes:           int64(FreeRADIUSTotalAuthUnknownTypes_Get(resp)),
		AccountingRequests:         int64(FreeRADIUSTotalAccountingRequests_Get(resp)),
		AccountingResponses:        int64(FreeRADIUSTotalAccountingResponses_Get(resp)),
		AcctDuplicateRequests:      int64(FreeRADIUSTotalAcctDuplicateRequests_Get(resp)),
		AcctMalformedRequests:      int64(FreeRADIUSTotalAcctMalformedRequests_Get(resp)),
		AcctInvalidRequests:        int64(FreeRADIUSTotalAcctInvalidRequests_Get(resp)),
		AcctDroppedRequests:        int64(FreeRADIUSTotalAcctDroppedRequests_Get(resp)),
		AcctUnknownTypes:           int64(FreeRADIUSTotalAcctUnknownTypes_Get(resp)),
		ProxyAccessRequests:        int64(FreeRADIUSTotalProxyAccessRequests_Get(resp)),
		ProxyAccessAccepts:         int64(FreeRADIUSTotalProxyAccessAccepts_Get(resp)),
		ProxyAccessRejects:         int64(FreeRADIUSTotalProxyAccessRejects_Get(resp)),
		ProxyAccessChallenges:      int64(FreeRADIUSTotalProxyAccessChallenges_Get(resp)),
		ProxyAuthResponses:         int64(FreeRADIUSTotalProxyAuthResponses_Get(resp)),
		ProxyAuthDuplicateRequests: int64(FreeRADIUSTotalProxyAuthDuplicateRequests_Get(resp)),
		ProxyAuthMalformedRequests: int64(FreeRADIUSTotalProxyAuthMalformedRequests_Get(resp)),
		ProxyAuthInvalidRequests:   int64(FreeRADIUSTotalProxyAuthInvalidRequests_Get(resp)),
		ProxyAuthDroppedRequests:   int64(FreeRADIUSTotalProxyAuthDroppedRequests_Get(resp)),
		ProxyAuthUnknownTypes:      int64(FreeRADIUSTotalProxyAuthUnknownTypes_Get(resp)),
		ProxyAccountingRequests:    int64(FreeRADIUSTotalProxyAccountingRequests_Get(resp)),
		ProxyAccountingResponses:   int64(FreeRADIUSTotalProxyAccountingResponses_Get(resp)),
		ProxyAcctDuplicateRequests: int64(FreeRADIUSTotalProxyAcctDuplicateRequests_Get(resp)),
		ProxyAcctMalformedRequests: int64(FreeRADIUSTotalProxyAcctMalformedRequests_Get(resp)),
		ProxyAcctInvalidRequests:   int64(FreeRADIUSTotalProxyAcctInvalidRequests_Get(resp)),
		ProxyAcctDroppedRequests:   int64(FreeRADIUSTotalProxyAcctDroppedRequests_Get(resp)),
		ProxyAcctUnknownTypes:      int64(FreeRADIUSTotalProxyAcctUnknownTypes_Get(resp)),
	}
}
