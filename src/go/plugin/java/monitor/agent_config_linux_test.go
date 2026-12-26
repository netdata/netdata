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

func TestPrivateFiles(t *testing.T) {
	req := testRequest(t)
	data := renderAgentConfig(req, "otel.traces.exporter=none", "/proc/42/fd/8")
	require.Contains(t, data, "otel.exporter.otlp.metrics.endpoint=https://127.0.0.1:19997/v1/metrics\n")
	require.Contains(t, data, "otel.exporter.otlp.metrics.headers=x-netdata-java-token="+req.Token+"\n")
	require.Contains(t, data, "otel.exporter.otlp.metrics.certificate=/proc/42/fd/8\n")
	require.Contains(t, data, "otel.resource.attributes=service.instance.id="+req.BootID+"-42:1\n")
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
