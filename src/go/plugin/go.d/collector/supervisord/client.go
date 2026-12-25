// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type supervisorClient interface {
	getAllProcessInfo(ctx context.Context) ([]processStatus, error)
	closeIdleConnections()
}

// rpcClient calls the Supervisor XML-RPC interface over HTTP(S) or a Unix socket.
type rpcClient struct {
	httpClient *http.Client
	url        string
}

func newRPCClient(ctx context.Context, serverURL *url.URL, cfg web.ClientConfig) (*rpcClient, error) {
	switch serverURL.Scheme {
	case "http", "https":
		httpClient, err := web.NewHTTPClient(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("create HTTP client: %w", err)
		}
		return &rpcClient{
			httpClient: httpClient,
			url:        serverURL.String(),
		}, nil
	case "unix":
		httpClient, err := newUnixSocketHTTPClient(ctx, serverURL.Path, cfg)
		if err != nil {
			return nil, err
		}
		// Every request goes to the socket, so the host is a placeholder. supervisorctl uses the same path.
		return &rpcClient{
			httpClient: httpClient,
			url:        "http://unix/RPC2",
		}, nil
	default:
		return nil, fmt.Errorf("unsupported URL scheme '%s': use 'http://', 'https://' or 'unix://'", serverURL.Scheme)
	}
}

func newUnixSocketHTTPClient(ctx context.Context, socketPath string, cfg web.ClientConfig) (*http.Client, error) {
	if cfg.ForceHTTP2 {
		return nil, errors.New("'force_http2' is not supported with a Unix socket")
	}
	transport, err := web.NewHTTPTransport(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create HTTP transport: %w", err)
	}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		dialer := net.Dialer{
			Timeout: cfg.Timeout.Duration(),
		}
		return dialer.DialContext(ctx, "unix", socketPath)
	}
	// A proxy request would still reach the socket and hand the proxy credentials to Supervisor.
	transport.Proxy = nil
	return web.NewHTTPClientWithTransport(cfg, transport), nil
}

const getAllProcessInfoMethod = "supervisor.getAllProcessInfo"

// The method takes no arguments, so every call sends the same body.
const getAllProcessInfoCall = `<?xml version="1.0"?><methodCall><methodName>` + getAllProcessInfoMethod +
	`</methodName><params></params></methodCall>`

// http://supervisord.org/api.html#supervisor.rpcinterface.SupervisorNamespaceRPCInterface.getAllProcessInfo
func (c *rpcClient) getAllProcessInfo(ctx context.Context) ([]processStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, strings.NewReader(getAllProcessInfoCall))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")

	var resp methodResponse
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &resp); err != nil {
		return nil, fmt.Errorf("call '%s': %w", getAllProcessInfoMethod, err)
	}
	processes, err := resp.processes()
	if err != nil {
		return nil, fmt.Errorf("call '%s': %w", getAllProcessInfoMethod, err)
	}
	return processes, nil
}

func (c *rpcClient) closeIdleConnections() {
	c.httpClient.CloseIdleConnections()
}

// methodResponse is an XML-RPC response. Supervisor reports a failed call as a fault with HTTP status 200.
type methodResponse struct {
	XMLName xml.Name      `xml:"methodResponse"`
	Params  []xmlrpcValue `xml:"params>param>value"`
	Fault   *xmlrpcValue  `xml:"fault>value"`
}

// xmlrpcValue decodes the XML-RPC value types that process information uses.
type xmlrpcValue struct {
	Array  *xmlrpcArray  `xml:"array"`
	Struct *xmlrpcStruct `xml:"struct"`
	Int    *string       `xml:"int"`
	I4     *string       `xml:"i4"`
	String *string       `xml:"string"`
	Text   string        `xml:",chardata"` // a value without a type element is a string
}

type xmlrpcArray struct {
	Values []xmlrpcValue `xml:"data>value"`
}

type xmlrpcStruct struct {
	Members []xmlrpcMember `xml:"member"`
}

type xmlrpcMember struct {
	Name  string      `xml:"name"`
	Value xmlrpcValue `xml:"value"`
}

func (v xmlrpcValue) text() string {
	if v.String != nil {
		return *v.String
	}
	return v.Text
}

func (v xmlrpcValue) integer() (int, error) {
	s := v.Int
	if s == nil {
		s = v.I4
	}
	if s == nil {
		return 0, errors.New("not an integer")
	}
	return strconv.Atoi(strings.TrimSpace(*s))
}

func (r methodResponse) processes() ([]processStatus, error) {
	if r.Fault != nil {
		return nil, r.Fault.faultError()
	}
	if len(r.Params) != 1 || r.Params[0].Array == nil {
		return nil, errors.New("unexpected response: the result is not an array")
	}

	var processes []processStatus
	for _, item := range r.Params[0].Array.Values {
		if item.Struct == nil {
			continue
		}
		p, err := item.Struct.processStatus()
		if err != nil {
			return nil, err
		}
		if p.name != "" && p.group != "" && p.stateName != "" {
			processes = append(processes, p)
		}
	}
	return processes, nil
}

func (s xmlrpcStruct) processStatus() (processStatus, error) {
	var p processStatus
	for _, m := range s.Members {
		var err error
		switch strings.ToLower(m.Name) {
		case "name":
			p.name = m.Value.text()
		case "group":
			p.group = m.Value.text()
		case "statename":
			p.stateName = m.Value.text()
		case "start":
			p.start, err = m.Value.integer()
		case "stop":
			p.stop, err = m.Value.integer()
		case "now":
			p.now, err = m.Value.integer()
		case "state":
			p.state, err = m.Value.integer()
		case "exitstatus":
			p.exitStatus, err = m.Value.integer()
		}
		if err != nil {
			return processStatus{}, fmt.Errorf("unexpected response: process field '%s': %w", m.Name, err)
		}
	}
	return p, nil
}

// faultError reports the faultCode and faultString members, such as "fault 6: SHUTDOWN_STATE" while Supervisor stops.
func (v xmlrpcValue) faultError() error {
	var code int
	var text string
	if v.Struct != nil {
		for _, m := range v.Struct.Members {
			switch m.Name {
			case "faultCode":
				code, _ = m.Value.integer()
			case "faultString":
				text = m.Value.text()
			}
		}
	}
	return fmt.Errorf("fault %d: %s", code, text)
}
