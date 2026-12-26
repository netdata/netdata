// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestReceiverAuthenticatesBeforeDecodeAndBindsIdentity(t *testing.T) {
	c := New(RuntimeConfig{})
	c.LiveInstrumentation = true
	a := attempt{Process: protocol.Process{PID: 42, StartTime: 1, BootID: "test", Application: "fixture-service"}, Token: strings.Repeat("a", 64)}
	c.restore(a)
	send := func(token string, data []byte) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/x-protobuf")
		r.Header.Set("x-netdata-java-token", token)
		w := httptest.NewRecorder()
		c.handleExport(w, r)
		return w.Code
	}
	assert.Equal(t, http.StatusUnauthorized, send("", []byte("bad protobuf")))
	assert.Equal(t, http.StatusUnauthorized, send(strings.Repeat("b", 64), []byte("bad protobuf")))
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	var req collectorv1.ExportMetricsServiceRequest
	require.NoError(t, protojson.Unmarshal(data, &req))
	wire, err := proto.Marshal(&req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, send(a.Token, wire), "another process identity cannot be forged by an admitted application")
	c.revoke(a.Process.Instance())
	assert.Equal(t, http.StatusUnauthorized, send(a.Token, wire))
}
