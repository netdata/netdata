// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

const javaSources = "../../../../../collectors/java.plugin/"

// The JVMs of this host use the settings and the extension for as long as they run.
func TestJavaSourcesMatchProtocol(t *testing.T) {
	settings, err := os.ReadFile(javaSources + "opentelemetry-javaagent.properties.in")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(string(settings), "\n"),
		fmt.Sprintf("otel.exporter.otlp.metrics.endpoint=http://%s:%d%s", ReceiverHost, ReceiverPort, MetricsPath))

	identity, err := os.ReadFile(javaSources + "extension/src/main/java/org/netdata/javaagent/ProcessIdentity.java")
	require.NoError(t, err)
	assert.Contains(t, string(identity), fmt.Sprintf("HEADER = %q;", ProcessHeader))
	assert.Contains(t, string(identity), fmt.Sprintf("THREAD = %q;", jvm.AgentThread))
}
