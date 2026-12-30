// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func tag(name, nodeID string) TagConfig {
	return TagConfig{
		Config: plctag.Config{
			Name: name,
		},
		NodeID: nodeID,
	}
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(c *Collector)
		wantErr string
	}{
		"valid":                   {change: func(*Collector) {}},
		"namespace URI":           {change: func(c *Collector) { c.Tags[0].NodeID = "nsu=http://plant;s=Speed" }},
		"scheme":                  {change: func(c *Collector) { c.URL = "http://127.0.0.1:4840" }, wantErr: "'url'"},
		"deprecated policy":       {change: func(c *Collector) { c.SecurityPolicy = "Basic256" }, wantErr: "'security_policy'"},
		"mode":                    {change: func(c *Collector) { c.SecurityMode = "Encrypt" }, wantErr: "'security_mode'"},
		"policy without mode":     {change: func(c *Collector) { c.SecurityPolicy = "Basic256Sha256" }, wantErr: "set both"},
		"secure, no certificate":  {change: func(c *Collector) { c.SecurityPolicy, c.SecurityMode = "Basic256Sha256", modeSign }, wantErr: "'client_cert'"},
		"password, no user":       {change: func(c *Collector) { c.Password = "x" }, wantErr: "without 'username'"},
		"no node ID":              {change: func(c *Collector) { c.Tags[0].NodeID = "" }, wantErr: "'node_id'"},
		"node ID that is no ID":   {change: func(c *Collector) { c.Tags[0].NodeID = "ns=x;s=Speed" }, wantErr: "'node_id'"},
		"URI without an ID":       {change: func(c *Collector) { c.Tags[0].NodeID = "nsu=http://plant" }, wantErr: "'node_id'"},
		"no tags":                 {change: func(c *Collector) { c.Tags = nil }, wantErr: "no tags"},
		"non-positive timeout":    {change: func(c *Collector) { c.Timeout = 0 }, wantErr: "'timeout'"},
		"tag name with uppercase": {change: func(c *Collector) { c.Tags[0].Name = "Speed" }, wantErr: "'name'"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Tags = []TagConfig{tag("speed", "ns=1;s=Speed")}
			test.change(c)
			err := c.Init(t.Context())
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			c.Cleanup(t.Context())
		})
	}
}

// A node ID must be encoded the same however it is written. The test server shares the library of the collector and
// accepts encodings that other servers do not.
func TestParseNodeID_Encoding(t *testing.T) {
	namespaces := []string{"http://opcfoundation.org/UA/", "urn:server", namespace}
	for _, id := range []string{"s=Speed", "i=70000", "i=5", "g=00000000-0000-0000-0000-000000000001", "b=YWJj"} {
		byIndex, err := parseNodeID("ns=2;"+id, nil)
		require.NoError(t, err)
		want, err := byIndex.Encode()
		require.NoError(t, err)

		byURI, err := parseNodeID("nsu="+namespace+";"+id, namespaces)
		require.NoError(t, err)
		got, err := byURI.Encode()
		require.NoError(t, err)
		assert.Equal(t, want, got, id)
		assert.Zero(t, got[0]&0xC0, "no namespace URI or server index follows")
	}
}

const namespace = "http://plant.example"

type testServer struct {
	*server.Server
	port int
	opts []server.Option
	vars map[string]any
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func startServer(t *testing.T, vars map[string]any, opts ...server.Option) *testServer {
	t.Helper()
	if len(opts) == 0 {
		opts = []server.Option{
			server.EnableSecurity("None", ua.MessageSecurityModeNone),
			server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		}
	}
	s := &testServer{
		port: freePort(t),
		opts: opts,
		vars: vars,
	}
	s.start(t)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (s *testServer) start(t *testing.T) {
	t.Helper()
	s.Server = server.New(append([]server.Option{server.EndPoint("127.0.0.1", s.port)}, s.opts...)...)
	ns := server.NewNodeNameSpace(s.Server, namespace)
	for name, value := range s.vars {
		ns.AddNewVariableStringNode(name, value)
	}
	require.NoError(t, s.Start(context.Background()))
}

func newTestCollector(t *testing.T, port int, tags ...TagConfig) *Collector {
	t.Helper()
	c := New()
	c.URL = fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)
	c.UpdateEvery = 10
	c.Timeout = confopt.Duration(2 * time.Second)
	c.Tags = tags
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collect(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	if got[online] == 1 {
		assert.Positive(t, got["poll_duration"])
	}
	return got
}

const (
	online  = `device_status{device_status="online"}`
	offline = `device_status{device_status="offline"}`
)

func TestCollector_Collect(t *testing.T) {
	bad := &ua.DataValue{
		EncodingMask: ua.DataValueValue | ua.DataValueStatusCode,
		Value:        ua.MustVariant(float64(1)),
		Status:       ua.StatusBadSensorFailure,
	}
	uncertain := &ua.DataValue{
		EncodingMask: ua.DataValueValue | ua.DataValueStatusCode,
		Value:        ua.MustVariant(float64(5)),
		Status:       ua.StatusUncertain,
	}
	s := startServer(t, map[string]any{
		"Speed": float32(1480.5), "Running": true, "Parts": uint32(70000), "Mode": int16(-3),
		"Name": "press", "Broken": bad, "Drifting": uncertain,
	})
	c := newTestCollector(t, s.port,
		tag("speed", "nsu="+namespace+";s=Speed"), tag("running", "ns=1;s=Running"), tag("parts", "ns=1;s=Parts"),
		tag("mode", "ns=1;s=Mode"), tag("drifting", "ns=1;s=Drifting"),
		tag("name", "ns=1;s=Name"), tag("broken", "ns=1;s=Broken"), tag("missing", "ns=1;s=Missing"),
	)
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	conn := c.conn

	got := collect(t, c)
	for name, want := range map[string]float64{
		online: 1, offline: 0,
		"tag_speed": 1480.5, "tag_running": 1, "tag_parts": 70000, "tag_mode": -3, "tag_drifting": 5,
		"tags_read": 5, "tags_failed": 3, "poll_requests": 1,
		`server_state{server_state="running"}`: 1, `server_state{server_state="failed"}`: 0,
	} {
		assert.Equal(t, want, got[name], name)
	}
	assert.NotContains(t, got, "tag_broken")
	assert.NotContains(t, got, "tag_name")
	assert.NotContains(t, got, "tag_missing")
	assert.Same(t, conn, c.conn, "one session serves every poll")
}

func TestCollector_RespectsTheReadLimitOfTheServer(t *testing.T) {
	vars := make(map[string]any)
	var tags []TagConfig
	for i := range 100 {
		name := fmt.Sprintf("V%d", i)
		vars[name] = int32(i)
		tags = append(tags, tag(fmt.Sprintf("v%d", i), "ns=1;s="+name))
	}
	s := startServer(t, vars)
	c := newTestCollector(t, s.port, tags...)
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, 32, c.conn.batch, "the limit the test server states")

	got := collect(t, c)
	assert.EqualValues(t, 100, got["tags_read"])
	assert.EqualValues(t, 4, got["poll_requests"])
	assert.EqualValues(t, 99, got["tag_v99"])

	// A server that states no limit, or a wrong one, refuses the request.
	c.conn.batch = defaultBatch
	assert.EqualValues(t, 100, collect(t, c)["tags_read"])
}

func TestCollector_Reconnects(t *testing.T) {
	s := startServer(t, map[string]any{"Speed": 1.5})
	link := startLink(t, s.port)
	c := newTestCollector(t, link.port, tag("speed", "ns=1;s=Speed"))
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	link.cut(true)
	assert.Equal(t, map[string]float64{online: 0, offline: 1}, collect(t, c))
	link.up.Store(true)
	assert.EqualValues(t, 1.5, collect(t, c)["tag_speed"])

	link.cut(false)
	got := collect(t, c)
	assert.EqualValues(t, 1, got[online], "a connection lost between two polls goes unnoticed")
	assert.EqualValues(t, 1.5, got["tag_speed"])
}

// link is a TCP proxy in front of the test server, which keeps serving open connections after it is closed.
type link struct {
	port int
	up   atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
}

func startLink(t *testing.T, port int) *link {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	k := &link{port: l.Addr().(*net.TCPAddr).Port}
	k.up.Store(true)
	t.Cleanup(func() {
		_ = l.Close()
		k.cut(true)
	})
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			if !k.up.Load() {
				_ = in.Close()
				continue
			}
			out, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				_ = in.Close()
				continue
			}
			k.mu.Lock()
			k.conns = append(k.conns, in, out)
			k.mu.Unlock()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		}
	}()
	return k
}

func (k *link) cut(stayDown bool) {
	k.up.Store(!stayDown)
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, conn := range k.conns {
		_ = conn.Close()
	}
	k.conns = nil
}

func TestCollector_Check_Failures(t *testing.T) {
	s := startServer(t, map[string]any{"Speed": 1.5})

	c := newTestCollector(t, s.port, tag("speed", "ns=1;s=Wrong"))
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), `tag "speed" (ns=1;s=Wrong)`)

	c = newTestCollector(t, freePort(t), tag("speed", "ns=1;s=Speed"))
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "get endpoints")

	c = newTestCollector(t, s.port, tag("speed", "nsu=http://other;s=Speed"))
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "node ID")
}

func TestCollector_SecureConnection(t *testing.T) {
	serverCert, serverKey := newCert(t, "urn:plant:server", 48*time.Hour)
	clientCert, clientKey := newCert(t, "urn:netdata:test", time.Hour)
	dir := t.TempDir()
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600))
		return path
	}
	clientCertFile := write("client.pem", "CERTIFICATE", clientCert)
	clientKeyFile := write("client.key", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(clientKey))
	serverCertFile := write("server.pem", "CERTIFICATE", serverCert)

	s := startServer(t, map[string]any{"Speed": 1.5},
		server.PrivateKey(serverKey), server.Certificate(serverCert),
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
	)
	secure := func() *Collector {
		c := newTestCollector(t, s.port, tag("speed", "ns=1;s=Speed"))
		c.SecurityPolicy, c.SecurityMode = "Basic256Sha256", modeSignAndEncrypt
		c.ClientCert, c.ClientKey = clientCertFile, clientKeyFile
		return c
	}

	c := secure()
	c.ServerCert = serverCertFile
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	got := collect(t, c)
	assert.EqualValues(t, 1.5, got["tag_speed"])
	assert.InDelta(t, 48*3600, got["server_certificate_time_left"], 120)

	c = secure()
	c.ServerCert = clientCertFile
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "not the one in 'server_cert'")

	c = newTestCollector(t, s.port, tag("speed", "ns=1;s=Speed"))
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "only Basic256Sha256/SignAndEncrypt")
}

func newCert(t *testing.T, uri string, validFor time.Duration) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	u, err := url.Parse(uri)
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: uri},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(validFor),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{u},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	return der, key
}
