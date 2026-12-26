// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRenderAgentConfig(t *testing.T) {
	req := testRequest(t)
	want := `otel.traces.exporter=none
otel.service.name=orders.jar
otel.resource.attributes=service.instance.id=` + testBootID + `-42:1
otel.javaagent.extensions=` + bundlePath("netdata-javaagent-extension.jar") + `
otel.exporter.otlp.metrics.endpoint=https://127.0.0.1:19997/v1/metrics
otel.exporter.otlp.metrics.headers=x-netdata-java-token=` + req.Token + `
otel.exporter.otlp.metrics.certificate=/proc/42/fd/8
`
	require.Equal(t, want, renderAgentConfig(req, "otel.traces.exporter=none", "/proc/42/fd/8"))
}

func TestWriteSealed(t *testing.T) {
	const data = "private data"
	path, err := writeSealed(data)
	require.NoError(t, err)
	descriptor, err := strconv.Atoi(filepath.Base(path))
	require.NoError(t, err)
	defer unix.Close(descriptor)
	require.True(t, visible(os.Getpid(), path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0400), info.Mode().Perm())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, string(got))
	_, err = unix.Write(descriptor, []byte("change"))
	require.ErrorIs(t, err, unix.EPERM)
}
