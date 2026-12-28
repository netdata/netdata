// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// statusV2Parser reads the client list of `status-version 2`, which separates fields with commas, and of
// `status-version 3`, which uses tabs. Each line starts with the name of its table. The HEADER line of a table comes
// first and names the columns, which depend on the version of OpenVPN.
//
// https://github.com/OpenVPN/openvpn/blob/v2.6.14/src/openvpn/multi.c#L843
type statusV2Parser struct {
	status    *vpnStatus
	separator string
	columns   *clientColumns
}

func (p *statusV2Parser) parseLine(line string) error {
	table, row, _ := strings.Cut(line, p.separator)

	switch table {
	case "HEADER":
		table, header, _ := strings.Cut(row, p.separator)
		if table != "CLIENT_LIST" {
			return nil
		}
		columns, err := parseClientColumns(strings.Split(header, p.separator))
		if err != nil {
			return fmt.Errorf("client list: %w", err)
		}
		p.columns = columns
	case "CLIENT_LIST":
		if p.columns == nil {
			return errors.New("client list: no header")
		}
		session, err := p.columns.parseSession(strings.Split(row, p.separator))
		if err != nil {
			return fmt.Errorf("client list: %w", err)
		}
		p.status.addSession(session)
	}
	return nil
}

// clientColumns has the position of each column in the rows of the client list.
type clientColumns struct {
	count          int
	commonName     int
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

// parseSession reads a row of the client list.
//
// OpenVPN does not escape the commas in a common name or username, so a row can have more fields than the header. The
// commas of the common name move the columns after it to the right, and those of the username do not. The number of
// commas in the common name is the first one that puts valid numbers in all number columns.
func (c *clientColumns) parseSession(row []string) (*clientSession, error) {
	extra := len(row) - c.count
	if extra < 0 {
		return nil, fmt.Errorf("%d fields in a row, expected at least %d", len(row), c.count)
	}

	for nameCommas := range extra {
		if session, err := c.parseSessionAt(row, nameCommas); err == nil {
			return session, nil
		}
	}
	return c.parseSessionAt(row, extra)
}

func (c *clientColumns) parseSessionAt(row []string, nameCommas int) (*clientSession, error) {
	received, err := parseNumber("Bytes Received", row[c.bytesReceived+nameCommas])
	if err != nil {
		return nil, err
	}
	sent, err := parseNumber("Bytes Sent", row[c.bytesSent+nameCommas])
	if err != nil {
		return nil, err
	}
	since, err := parseNumber("Connected Since (time_t)", row[c.connectedSince+nameCommas])
	if err != nil {
		return nil, err
	}

	return &clientSession{
		commonName:     strings.Join(row[c.commonName:c.commonName+nameCommas+1], ","),
		bytesReceived:  received,
		bytesSent:      sent,
		connectedSince: int64(since),
	}, nil
}
