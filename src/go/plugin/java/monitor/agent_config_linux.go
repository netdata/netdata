// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

func properties(req protocol.AttachRequest, base, certificate string) string {
	return fmt.Sprintf(`%s
otel.service.name=%s
otel.resource.attributes=service.instance.id=%s
otel.javaagent.extensions=%s
otel.exporter.otlp.metrics.endpoint=https://%s:%d%s
otel.exporter.otlp.metrics.headers=%s=%s
otel.exporter.otlp.metrics.certificate=%s
`, base, req.Application, req.Instance(), filepath.Join(bundle(), javaAgentExtension),
		protocol.ReceiverHost, protocol.ReceiverPort, protocol.MetricsPath,
		protocol.TokenHeader, req.Token, certificate)
}

// A sealed, owner-only memfd survives exec and disappears even on SIGKILL.
// The target opens it synchronously via procfs, including under PrivateTmp.
func privateFile(data string) (string, error) {
	fd, err := unix.MemfdCreate("netdata-java", unix.MFD_ALLOW_SEALING)
	if err != nil {
		return "", err
	}
	if err = unix.Fchmod(fd, 0400); err == nil {
		var n int
		n, err = unix.Write(fd, []byte(data))
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
	}
	if err == nil {
		_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_WRITE|unix.F_SEAL_SEAL)
	}
	if err != nil {
		_ = unix.Close(fd)
		return "", err
	}
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), fd), nil
}
