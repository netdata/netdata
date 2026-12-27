// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

// writeAgentConfig returns the path of the private agent properties. They refer
// to the receiver certificate, which is private too.
func writeAgentConfig(req protocol.AttachRequest) (string, error) {
	base, err := os.ReadFile(bundlePath(agentProperties))
	if err != nil {
		return "", err
	}
	certificate, err := writeSealed(req.Certificate)
	if err != nil {
		return "", err
	}
	config, err := writeSealed(renderAgentConfig(req, string(base), certificate))
	if err != nil || !visible(req.PID, config) || !visible(req.PID, certificate) {
		return "", errors.New("private configuration unavailable in target filesystem")
	}
	return config, nil
}

func renderAgentConfig(req protocol.AttachRequest, base, certificatePath string) string {
	return fmt.Sprintf(`%s
otel.service.name=%s
otel.resource.attributes=service.instance.id=%s
otel.javaagent.extensions=%s
otel.exporter.otlp.metrics.endpoint=https://%s:%d%s
otel.exporter.otlp.metrics.headers=%s=%s
otel.exporter.otlp.metrics.certificate=%s
`, base, req.Application, req.Instance(), bundlePath(agentExtension),
		protocol.ReceiverHost, protocol.ReceiverPort, protocol.MetricsPath,
		protocol.TokenHeader, req.Token, certificatePath)
}

// writeSealed stores data in a sealed, owner-only memfd, which survives exec and
// disappears even on SIGKILL. The target opens the returned path synchronously
// via procfs, including under PrivateTmp.
func writeSealed(data string) (string, error) {
	fd, err := unix.MemfdCreate("netdata-java", unix.MFD_ALLOW_SEALING)
	if err != nil {
		return "", err
	}
	if err := fillAndSeal(fd, data); err != nil {
		_ = unix.Close(fd)
		return "", err
	}
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), fd), nil
}

func fillAndSeal(fd int, data string) error {
	if err := unix.Fchmod(fd, 0400); err != nil {
		return err
	}
	n, err := unix.Write(fd, []byte(data))
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	const seals = unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_WRITE | unix.F_SEAL_SEAL
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, seals)
	return err
}
