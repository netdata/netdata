// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"encoding/json"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

type nvmeCLI interface {
	list() (*nvmeList, error)
	smartLog(controllerPath string) (*nvmeSmartLog, error)
}

// ndsudoNVMeCLI runs nvme through ndsudo, which needs no sudo setup.
type ndsudoNVMeCLI struct {
	*logger.Logger

	timeout time.Duration
}

func (n *ndsudoNVMeCLI) list() (*nvmeList, error) {
	return decodeJSON[nvmeList](ndexec.RunNDSudo(n.Logger, n.timeout, "nvme-list"))
}

func (n *ndsudoNVMeCLI) smartLog(controllerPath string) (*nvmeSmartLog, error) {
	return decodeJSON[nvmeSmartLog](ndexec.RunNDSudo(n.Logger, n.timeout, "nvme-smart-log", "--device", controllerPath))
}

func decodeJSON[T any](data []byte, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return &v, nil
}
