// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/wmi/collector/windows/internal/wmiquery"
)

// safeTransportError keeps only the operation and the transport's classified
// message, which hold fixed text and protocol status codes. Other error text can
// carry account names or server-supplied details, so it stays the private cause.
func safeTransportError(operation string, err error) error {
	if detail := wmiquery.SafeMessage(err); detail != "" {
		return dyncfg.NewPublicError(operation+": "+detail, err)
	}
	return dyncfg.NewPublicError(operation, err)
}

// publicError reports a failure in fixed text, which the Agent shows even for
// jobs whose options use secret references.
func publicError(message string) error {
	return dyncfg.NewPublicError(message, errors.New(message))
}
