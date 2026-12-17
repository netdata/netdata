// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"bytes"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

var errJailNotFound = errors.New("jail does not exist")

// fail2banClient returns the output of the fail2ban-client status commands.
type fail2banClient interface {
	status() ([]byte, error)
	// jailStatus returns errJailNotFound for a jail that Fail2ban does not have.
	jailStatus(jail string) ([]byte, error)
}

// ndsudoFail2banClient runs fail2ban-client through ndsudo: only root can access the Fail2ban socket.
type ndsudoFail2banClient struct {
	*logger.Logger

	timeout       time.Duration
	useHostSocket bool // use the socket of the host, mounted into the container of the Agent
}

func (f *ndsudoFail2banClient) status() ([]byte, error) {
	cmd := "fail2ban-client-status"
	if f.useHostSocket {
		cmd = "fail2ban-client-status-socket"
	}
	return ndexec.RunNDSudo(f.Logger, f.timeout, cmd)
}

func (f *ndsudoFail2banClient) jailStatus(jail string) ([]byte, error) {
	cmd := "fail2ban-client-status-jail"
	if f.useHostSocket {
		cmd = "fail2ban-client-status-jail-socket"
	}
	output, err := ndexec.RunNDSudo(f.Logger, f.timeout, cmd, "--jail", jail)
	if err != nil && bytes.HasPrefix(bytes.TrimSpace(output), []byte("Sorry but the jail")) {
		return nil, errJailNotFound
	}
	return output, err
}
