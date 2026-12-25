// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"strings"
)

// statisticsParser reads the status of an OpenVPN client or of a point-to-point tunnel, which has the traffic of the
// tunnel and no client list. The format is the same in every `status-version`.
//
// https://github.com/OpenVPN/openvpn/blob/v2.6.14/src/openvpn/sig.c#L301
type statisticsParser struct {
	status *vpnStatus
}

func (p *statisticsParser) parseLine(line string) error {
	name, value, _ := strings.Cut(line, ",")

	var err error
	switch name {
	case "TCP/UDP read bytes":
		p.status.bytesReceived, err = parseNumber(name, value)
	case "TCP/UDP write bytes":
		p.status.bytesSent, err = parseNumber(name, value)
	}
	return err
}
