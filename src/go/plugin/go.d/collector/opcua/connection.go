// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	opcualib "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

const (
	applicationName = "Netdata Agent"
	applicationURI  = "urn:netdata:agent"

	// defaultBatch is for servers that state no limit. It keeps a response within the message size servers accept.
	defaultBatch = 500
	closeTimeout = 2 * time.Second
)

// connection is a session with the server and what is known about the server for as long as it lasts.
type connection struct {
	client *opcualib.Client
	// batch is how many nodes the server accepts in one read request.
	batch int
	nodes []*ua.NodeID
	// certExpires is zero when the server presents no certificate.
	certExpires time.Time
}

func (c *Collector) connect(ctx context.Context) (*connection, error) {
	timeouts := []opcualib.Option{
		opcualib.DialTimeout(c.Timeout.Duration()),
		opcualib.RequestTimeout(c.Timeout.Duration()),
	}
	endpoints, err := opcualib.GetEndpoints(ctx, c.URL, timeouts...)
	if err != nil {
		return nil, fmt.Errorf("get endpoints: %w", err)
	}
	if len(endpoints) == 0 && c.SecurityMode == modeNone && c.Username == "" {
		// Behind address translation, a server may not recognize the address it is asked about, and offer nothing.
		// A plain connection needs nothing from the list.
		endpoints = []*ua.EndpointDescription{{
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			SecurityMode:      ua.MessageSecurityModeNone,
		}}
	}
	endpoint, err := opcualib.SelectEndpoint(endpoints, c.SecurityPolicy, modes[c.SecurityMode])
	if err != nil {
		return nil, fmt.Errorf("the server does not offer security policy %s with mode %s, only %s",
			c.SecurityPolicy, c.SecurityMode, describeEndpoints(endpoints))
	}
	cert, err := c.verifyServerCert(endpoint.ServerCertificate)
	if err != nil {
		return nil, err
	}

	auth, tokenType := opcualib.AuthAnonymous(), ua.UserTokenTypeAnonymous
	if c.Username != "" {
		auth, tokenType = opcualib.AuthUsername(c.Username, c.Password), ua.UserTokenTypeUserName
	}
	opts := append(timeouts,
		opcualib.ApplicationName(applicationName),
		opcualib.ApplicationURI(applicationURI),
		opcualib.SessionName(applicationName),
		// The collector reconnects at its own pace. The library would retry without pause.
		opcualib.AutoReconnect(false),
		auth,
	)
	if c.SecurityMode != modeNone {
		// The certificate also replaces the application URI: the server compares the two.
		opts = append(opts, opcualib.CertificateFile(c.ClientCert), opcualib.PrivateKeyFile(c.ClientKey))
	}
	opts = append(opts, opcualib.SecurityFromEndpoint(endpoint, tokenType))

	// The address in the endpoint is the server's own view and often does not resolve here. Use the configured one.
	client, err := opcualib.NewClient(c.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	if err := client.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	conn := &connection{
		client: client,
		batch:  defaultBatch,
	}
	if cert != nil {
		conn.certExpires = cert.NotAfter
	}
	for _, tag := range c.Tags {
		nodeID, err := parseNodeID(tag.NodeID, client.Namespaces())
		if err != nil {
			conn.close()
			return nil, fmt.Errorf("tag %q: node ID %q: %w", tag.Name, tag.NodeID, err)
		}
		conn.nodes = append(conn.nodes, nodeID)
	}

	limit, err := client.Read(ctx, readRequest(0, []*ua.NodeID{
		ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead),
	}))
	if err == nil && len(limit.Results) == 1 {
		// Zero means no limit.
		if n, ok := numericValue(limit.Results[0]); ok && n >= 1 {
			conn.batch = min(int(n), defaultBatch)
		}
	}
	return conn, nil
}

func (conn *connection) close() {
	// The caller's context may be canceled already. The server still has to learn that the session is over, because
	// it has only a few.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = conn.client.Close(ctx)
}

// verifyServerCert returns the parsed server certificate, or nil when there is none. With 'server_cert' set, no other
// certificate is accepted.
func (c *Collector) verifyServerCert(der []byte) (*x509.Certificate, error) {
	if c.ServerCert != "" {
		want, err := readCert(c.ServerCert)
		if err != nil {
			return nil, fmt.Errorf("read 'server_cert': %w", err)
		}
		// A server may append the certificates of its issuers.
		if !bytes.HasPrefix(der, want) {
			return nil, errors.New("the server certificate is not the one in 'server_cert'")
		}
	}
	if len(der) == 0 {
		return nil, nil
	}
	certs, err := x509.ParseCertificates(der)
	if err != nil || len(certs) == 0 {
		// Embedded servers send certificates that Go rejects. Only the expiry chart needs it parsed.
		c.Debugf("cannot parse the server certificate: %v", err)
		return nil, nil
	}
	return certs[0], nil
}

func readCert(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if block, _ := pem.Decode(data); block != nil {
		data = block.Bytes
	}
	if len(data) == 0 {
		return nil, errors.New("the file is empty")
	}
	return data, nil
}

func describeEndpoints(endpoints []*ua.EndpointDescription) string {
	var list []string
	for _, e := range endpoints {
		policy := e.SecurityPolicyURI[strings.LastIndex(e.SecurityPolicyURI, "#")+1:]
		mode := strings.TrimPrefix(e.SecurityMode.String(), "MessageSecurityMode")
		list = append(list, policy+"/"+mode)
	}
	if len(list) == 0 {
		return "no endpoints"
	}
	return strings.Join(list, ", ")
}
