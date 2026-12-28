// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"fmt"
	"strings"
	"time"
)

// statusV1Parser reads the client list of `status-version 1`, the default of OpenVPN. It is between the header of the
// list and the routing table:
//
//	Common Name,Real Address,Bytes Received,Bytes Sent,Connected Since
//	laptop-1,192.0.2.1:50000,3084,3185,2022-07-08 15:14:42
//	ROUTING TABLE
//
// https://github.com/OpenVPN/openvpn/blob/v2.6.14/src/openvpn/multi.c#L843
type statusV1Parser struct {
	status       *vpnStatus
	inClientList bool
}

func (p *statusV1Parser) parseLine(line string) error {
	switch {
	case line == "ROUTING TABLE":
		p.inClientList = false
	case p.inClientList:
		session, err := parseV1Session(line)
		if err != nil {
			return fmt.Errorf("client list: %w", err)
		}
		p.status.addSession(session)
	case strings.HasPrefix(line, "Common Name,"):
		p.inClientList = true
	}
	return nil
}

func parseV1Session(row string) (*clientSession, error) {
	const fieldsAfterName = 4

	// OpenVPN does not escape the commas in a common name, so everything before the last four fields is the name.
	fields := strings.Split(row, ",")
	nameFields := len(fields) - fieldsAfterName
	if nameFields < 1 {
		return nil, fmt.Errorf("%d fields in a row, expected at least %d", len(fields), fieldsAfterName+1)
	}
	name, values := fields[:nameFields], fields[nameFields:]

	received, err := parseNumber("Bytes Received", values[1])
	if err != nil {
		return nil, err
	}
	sent, err := parseNumber("Bytes Sent", values[2])
	if err != nil {
		return nil, err
	}

	return &clientSession{
		commonName:     strings.Join(name, ","),
		bytesReceived:  received,
		bytesSent:      sent,
		connectedSince: parseV1Time(values[3]),
	}, nil
}

// parseV1Time returns 0 if the time is not valid. The file has no time zone, so it must be the one of this host.
func parseV1Time(value string) int64 {
	for _, layout := range []string{
		time.DateTime, // since OpenVPN 2.5
		time.ANSIC,
	} {
		if t, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return t.Unix()
		}
	}
	return 0
}
