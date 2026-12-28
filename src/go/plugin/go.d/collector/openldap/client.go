// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/go-ldap/ldap/v3"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// ldapConn is one connection to an LDAP server. It must not be used for another search after a failed one.
type ldapConn interface {
	// connect opens the connection and authenticates on it.
	connect(context.Context) error
	disconnect()
	search(*ldap.SearchRequest) ([]*ldap.Entry, error)
}

func newLDAPConn(cfg Config) ldapConn {
	return &ldapClient{
		cfg: cfg,
	}
}

type ldapClient struct {
	cfg  Config
	conn *ldap.Conn // nil while disconnected
}

func (c *ldapClient) connect(ctx context.Context) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	if err := c.bind(conn); err != nil {
		_ = conn.Close()
		return requestError("bind", err)
	}
	c.conn = conn
	return nil
}

func (c *ldapClient) disconnect() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

func (c *ldapClient) search(req *ldap.SearchRequest) ([]*ldap.Entry, error) {
	resp, err := c.conn.Search(req)
	if err != nil {
		return nil, requestError("search "+req.BaseDN, err)
	}
	return resp.Entries, nil
}

func (c *ldapClient) dial(ctx context.Context) (*ldap.Conn, error) {
	tlsConfig, err := tlscfg.NewTLSConfig(ctx, c.cfg.TLSConfig)
	if err != nil {
		return nil, fmt.Errorf("create TLS config: %w", err)
	}

	opts := []ldap.DialOpt{
		ldap.DialWithDialer(&net.Dialer{
			Timeout: c.cfg.Timeout.Duration(),
		}),
	}
	if tlsConfig != nil {
		opts = append(opts, ldap.DialWithTLSConfig(tlsConfig))
	}

	conn, err := ldap.DialURL(c.cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to the LDAP server: %w", err)
	}
	// The dialer covers only the connection and the TLS handshake.
	conn.SetTimeout(c.cfg.Timeout.Duration())
	return conn, nil
}

func (c *ldapClient) bind(conn *ldap.Conn) error {
	if c.cfg.Password == "" {
		return conn.UnauthenticatedBind(c.cfg.Username)
	}
	return conn.Bind(c.cfg.Username, c.cfg.Password)
}

// requestError makes the result code of the server a public message. Netdata hides every other message of a job that
// takes an option, such as its password, from a secret reference.
func requestError(request string, err error) error {
	ldapErr, ok := errors.AsType[*ldap.Error](err)
	if !ok || ldapErr.ResultCode >= ldap.ErrorNetwork { // go-ldap uses these codes for its own errors.
		return fmt.Errorf("%s: %w", request, err)
	}

	name := ldap.LDAPResultCodeMap[ldapErr.ResultCode]
	result := dyncfg.NewPublicError(fmt.Sprintf("%s: LDAP result code %d %q", request, ldapErr.ResultCode, name), err)
	if diagnostic := ldapErr.Err.Error(); diagnostic != "" {
		return fmt.Errorf("%w: %s", result, diagnostic)
	}
	return result
}
