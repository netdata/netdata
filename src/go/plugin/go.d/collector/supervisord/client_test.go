// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// The fixtures are responses of Supervisor 4.2.5 (Debian 13 package): getAllProcessInfo with running, fatal,
// exited, never started and grouped processes, and the fault for an unknown method.
var (
	dataGetAllProcessInfo, _ = os.ReadFile("testdata/getAllProcessInfo.xml")
	dataFault, _             = os.ReadFile("testdata/fault.xml")
)

func TestRPCClient_GetAllProcessInfo(t *testing.T) {
	tests := map[string]struct {
		status   int
		response string
		want     []processStatus
		wantErr  string
	}{
		"processes": {
			response: string(dataGetAllProcessInfo),
			want: []processStatus{
				{
					name:      "app.one",
					group:     "app.one",
					start:     1797627618,
					now:       1797628172,
					state:     20,
					stateName: "RUNNING",
				},
				{name: "broken", group: "broken", start: 1797628169, now: 1797628172, state: 200, stateName: "FATAL"},
				{
					name:       "failing",
					group:      "failing",
					start:      1797627618,
					stop:       1797627618,
					now:        1797628172,
					state:      100,
					stateName:  "EXITED",
					exitStatus: 3,
				},
				{name: "idle", group: "idle", now: 1797628172, stateName: "STOPPED"},
				{name: "web_00", group: "web", start: 1797627618, now: 1797628172, state: 20, stateName: "RUNNING"},
				{name: "web_01", group: "web", start: 1797627618, now: 1797628172, state: 20, stateName: "RUNNING"},
			},
		},
		"empty inventory": {
			response: `<?xml version='1.0'?><methodResponse><params><param><value><array><data>` +
				`</data></array></value></param></params></methodResponse>`,
		},
		"untyped strings, i4 integers and entries that are not processes": {
			response: `<methodResponse><params><param><value><array><data>` +
				`<value><string>not a process</string></value>` +
				`<value><struct><member><name>name</name><value>web_00</value></member>` +
				`<member><name>group</name><value>web</value></member>` +
				`<member><name>statename</name><value>RUNNING</value></member>` +
				`<member><name>state</name><value><i4> 20 </i4></value></member></struct></value>` +
				`<value><struct><member><name>name</name><value>unnamed group</value></member></struct></value>` +
				`</data></array></value></param></params></methodResponse>`,
			want: []processStatus{{name: "web_00", group: "web", state: 20, stateName: "RUNNING"}},
		},
		"XML-RPC fault": {
			response: string(dataFault),
			wantErr:  "call 'supervisor.getAllProcessInfo': fault 1: UNKNOWN_METHOD",
		},
		"HTTP error status": {
			status:  http.StatusUnauthorized,
			wantErr: "returned HTTP status code: 401",
		},
		"not an XML-RPC response": {
			response: "<html><body>Supervisor status</body></html>",
			wantErr:  "error on parsing response from",
		},
		"result is not an array": {
			response: `<methodResponse><params><param><value><string>OK</string></value></param></params></methodResponse>`,
			wantErr:  "the result is not an array",
		},
		"integer field is not an integer": {
			response: `<methodResponse><params><param><value><array><data><value><struct>` +
				`<member><name>state</name><value><string>RUNNING</string></value></member>` +
				`</struct></value></data></array></value></param></params></methodResponse>`,
			wantErr: "process field 'state': not an integer",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var requests []rpcRequest
			srv := newRPCServer(t, &requests, test.status, test.response)
			client := newTestRPCClient(t, srv.URL+"/RPC2")

			processes, err := client.getAllProcessInfo(t.Context())

			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, test.want, processes)
			assert.Equal(t, []rpcRequest{getAllProcessInfoRequest("/RPC2", "")}, requests)
		})
	}
}

func TestRPCClient_SendsURLCredentials(t *testing.T) {
	var requests []rpcRequest
	srv := newRPCServer(t, &requests, 0, string(dataGetAllProcessInfo))
	u, err := url.Parse(srv.URL + "/RPC2")
	require.NoError(t, err)
	u.User = url.UserPassword("netdata", "x9k4")
	client := newTestRPCClient(t, u.String())

	_, err = client.getAllProcessInfo(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []rpcRequest{getAllProcessInfoRequest("/RPC2", "netdata:x9k4")}, requests)
}

func TestRPCClient_HonorsContext(t *testing.T) {
	var requests []rpcRequest
	srv := newRPCServer(t, &requests, 0, string(dataGetAllProcessInfo))
	client := newTestRPCClient(t, srv.URL+"/RPC2")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := client.getAllProcessInfo(ctx)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, requests)
}

type rpcRequest struct {
	Method           string
	URI              string
	ContentType      string
	Credentials      string
	ProxyCredentials string
	Body             string
}

func getAllProcessInfoRequest(uri, credentials string) rpcRequest {
	return rpcRequest{
		Method:      http.MethodPost,
		URI:         uri,
		ContentType: "text/xml",
		Credentials: credentials,
		Body: `<?xml version="1.0"?><methodCall><methodName>supervisor.getAllProcessInfo</methodName>` +
			`<params></params></methodCall>`,
	}
}

func newRPCServer(t *testing.T, requests *[]rpcRequest, status int, response string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(rpcHandler(requests, status, response))
	t.Cleanup(srv.Close)
	return srv
}

// rpcHandler records each request and answers it with the response, after the status when it is set.
func rpcHandler(requests *[]rpcRequest, status int, response string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := rpcRequest{
			Method:           r.Method,
			URI:              r.RequestURI,
			ContentType:      r.Header.Get("Content-Type"),
			ProxyCredentials: r.Header.Get("Proxy-Authorization"),
			Body:             string(body),
		}
		if user, pass, ok := r.BasicAuth(); ok {
			req.Credentials = user + ":" + pass
		}
		*requests = append(*requests, req)
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, response)
	})
}

func newTestRPCClient(t *testing.T, rawURL string) *rpcClient {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	client, err := newRPCClient(t.Context(), u, web.ClientConfig{})
	require.NoError(t, err)
	t.Cleanup(client.closeIdleConnections)
	return client
}
