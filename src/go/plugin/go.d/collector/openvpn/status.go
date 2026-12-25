// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type serverStatus struct {
	time     int64 // Unix time on the server
	sessions []clientSession
}

// clientSession is the connection of one client.
type clientSession struct {
	user           string // the username, or the common name of the certificate if the client has no username
	bytesReceived  int64
	bytesSent      int64
	connectedSince int64 // Unix time on the server
}

// undefinedName stands for a username or common name that the client does not have.
const undefinedName = "UNDEF"

// statusParser reads the lines of a status reply. Each line has the name of its table and then the fields, separated by
// tabs. The HEADER line of a table comes first and names its columns, which depend on the version of OpenVPN.
// https://github.com/OpenVPN/openvpn/blob/v2.6.14/src/openvpn/multi.c#L843
type statusParser struct {
	columns *clientColumns
	status  serverStatus
}

func (p *statusParser) parseLine(line string) error {
	fields := strings.Split(line, "\t")

	switch fields[0] {
	case "TIME":
		// TIME, the time as text, the Unix time
		seconds, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
		if err != nil {
			return fmt.Errorf("server time: %w", err)
		}
		p.status.time = seconds
	case "HEADER":
		if len(fields) < 2 || fields[1] != "CLIENT_LIST" {
			return nil
		}
		columns, err := parseClientColumns(fields[1:])
		if err != nil {
			return fmt.Errorf("client list: %w", err)
		}
		p.columns = columns
	case "CLIENT_LIST":
		if p.columns == nil {
			return errors.New("client list: no header")
		}
		session, err := p.columns.parseSession(fields)
		if err != nil {
			return fmt.Errorf("client list: %w", err)
		}
		// A client has no name until it is authenticated.
		if session.user != undefinedName {
			p.status.sessions = append(p.status.sessions, *session)
		}
	}
	return nil
}

// clientColumns has the position of each column in the rows of the client list.
type clientColumns struct {
	count          int
	commonName     int
	username       int
	bytesReceived  int
	bytesSent      int
	connectedSince int
}

func parseClientColumns(header []string) (*clientColumns, error) {
	columns := clientColumns{
		count: len(header),
	}

	for _, column := range []struct {
		name     string
		position *int
	}{
		{"Common Name", &columns.commonName},
		{"Username", &columns.username},
		{"Bytes Received", &columns.bytesReceived},
		{"Bytes Sent", &columns.bytesSent},
		{"Connected Since (time_t)", &columns.connectedSince},
	} {
		i := slices.Index(header, column.name)
		if i == -1 {
			return nil, fmt.Errorf("no column %q", column.name)
		}
		*column.position = i
	}
	return &columns, nil
}

func (c *clientColumns) parseSession(row []string) (*clientSession, error) {
	if len(row) != c.count {
		return nil, fmt.Errorf("%d fields in a row, expected %d", len(row), c.count)
	}

	session := clientSession{
		user: row[c.username],
	}
	if session.user == undefinedName {
		session.user = row[c.commonName]
	}

	for _, field := range []struct {
		position int
		value    *int64
	}{
		{c.bytesReceived, &session.bytesReceived},
		{c.bytesSent, &session.bytesSent},
		{c.connectedSince, &session.connectedSince},
	} {
		value, err := strconv.ParseInt(row[field.position], 10, 64)
		if err != nil {
			return nil, err
		}
		*field.value = value
	}
	return &session, nil
}
