// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// boincConn is one GUI RPC connection to a BOINC client. It must not be used for another request after a failed one.
type boincConn interface {
	connect() error
	disconnect()
	// getResults returns every task of the client, active or not.
	getResults() ([]taskResult, error)
}

func newBoincConn(cfg Config, log *logger.Logger) boincConn {
	return &boincClient{
		Logger:   log,
		password: cfg.Password,
		sock: socket.New(socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		}),
	}
}

// boincClient sends requests of the BOINC GUI RPC protocol.
// https://github.com/BOINC/boinc/wiki/GuiRpcProtocol
type boincClient struct {
	*logger.Logger

	password      string
	sock          socket.Client
	authenticated bool
}

const (
	replyStart = "<boinc_gui_rpc_reply>"
	replyEnd   = "</boinc_gui_rpc_reply>"
	// messageEnd follows every request and reply.
	messageEnd = "\x03"
)

// errUnauthorized is the reply to a request that needs authentication, and to a wrong password.
var errUnauthorized = errors.New("unauthorized")

func (c *boincClient) connect() error {
	return c.sock.Connect()
}

func (c *boincClient) disconnect() {
	_ = c.sock.Disconnect()
}

// getResults authenticates only when the BOINC client asks for it with <unauthorized/>. The client decides by the
// address that a connection comes from: it asks unless that is a loopback address or a Unix socket of its own host.
// A connection through a Docker port mapping, for example, comes from another address.
func (c *boincClient) getResults() ([]taskResult, error) {
	req := &rpcRequest{
		GetResults: &getResultsRequest{},
	}

	reply, err := c.call(req)
	if errors.Is(err, errUnauthorized) && !c.authenticated {
		if err := c.authenticate(); err != nil {
			return nil, err
		}
		reply, err = c.call(req)
	}
	if err != nil {
		return nil, fmt.Errorf("get_results: %w", err)
	}
	return reply.Results, nil
}

// authenticate answers the challenge of the client: auth2 sends the MD5 hash of the auth1 nonce followed by the
// password.
func (c *boincClient) authenticate() error {
	reply, err := c.call(&rpcRequest{
		Auth1: &struct{}{},
	})
	if err != nil {
		return fmt.Errorf("auth1: %w", err)
	}
	if reply.Nonce == nil {
		return errors.New("auth1: the reply has no nonce")
	}

	reply, err = c.call(&rpcRequest{
		Auth2: &auth2Request{
			NonceHash: nonceHash(*reply.Nonce, c.password),
		},
	})
	if errors.Is(err, errUnauthorized) {
		// Only the public message stays in the log of a job that takes its password from a secret reference.
		if c.password == "" {
			return dyncfg.NewPublicError("the BOINC client requires a GUI RPC password, and none is set", err)
		}
		return dyncfg.NewPublicError("the BOINC client rejected the GUI RPC password", err)
	}
	if err != nil {
		return fmt.Errorf("auth2: %w", err)
	}
	if reply.Authorized == nil {
		return errors.New("auth2: the reply has no authorization")
	}

	c.authenticated = true
	return nil
}

func (c *boincClient) call(req *rpcRequest) (*rpcReply, error) {
	body, err := xml.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	body = append(body, messageEnd...)

	var buf bytes.Buffer
	var complete bool
	readLine := func(line []byte) (bool, error) {
		// Reading stops at the last line of a reply. When the messageEnd after that line arrives later, it starts
		// the next reply on the connection.
		s := strings.TrimSpace(strings.TrimPrefix(string(line), messageEnd))
		if s == "" {
			return true, nil
		}
		if buf.Len() == 0 && s != replyStart {
			return false, fmt.Errorf("unexpected reply: %s", s)
		}
		buf.WriteString(s)
		complete = s == replyEnd
		return !complete, nil
	}
	if err := c.sock.Command(string(body), readLine); err != nil {
		return nil, err
	}
	if !complete {
		// A BOINC client closes the connection of a host that it does not allow without a reply.
		return nil, errors.New("the connection closed before a complete reply")
	}

	if logger.Level.Enabled(slog.LevelDebug) {
		c.Debugf("received reply: %s", buf.String())
	}

	var reply rpcReply
	if err := xml.Unmarshal(buf.Bytes(), &reply); err != nil {
		return nil, fmt.Errorf("decode reply: %w", err)
	}

	switch {
	case reply.Unauthorized != nil:
		return nil, errUnauthorized
	case reply.BadRequest != nil:
		return nil, errors.New("bad request")
	case reply.Error != nil:
		return nil, fmt.Errorf("error reply: %s", *reply.Error)
	}
	return &reply, nil
}

func nonceHash(nonce, password string) string {
	sum := md5.Sum([]byte(nonce + password))
	return hex.EncodeToString(sum[:])
}
