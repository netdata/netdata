// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// vpnStatus is the content of a status file.
type vpnStatus struct {
	bytesReceived uint64 // from all clients, also those without a common name
	bytesSent     uint64
	sessions      []clientSession // only of clients with a common name
}

// clientSession is the connection of one client.
type clientSession struct {
	commonName     string
	bytesReceived  uint64
	bytesSent      uint64
	connectedSince int64 // Unix time, 0 if unknown
}

// undefinedName stands for the common name of every client that does not have one.
const undefinedName = "UNDEF"

func (s *vpnStatus) addSession(session *clientSession) {
	s.bytesReceived += session.bytesReceived
	s.bytesSent += session.bytesSent
	if session.commonName != undefinedName {
		s.sessions = append(s.sessions, *session)
	}
}

func readStatusFile(path string) (*vpnStatus, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	status, err := parseStatus(file)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return status, nil
}

// parseStatus reads a status file in any format. Errors never contain text of the file, which can be any file that the
// configuration names.
func parseStatus(r io.Reader) (*vpnStatus, error) {
	lines := bufio.NewScanner(r)
	if !lines.Scan() {
		if err := lines.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("the file is empty")
	}

	status := &vpnStatus{}
	parser := newLineParser(lines.Text(), status)
	if parser == nil {
		return nil, errors.New("not an OpenVPN status file")
	}

	for lines.Scan() {
		line := lines.Text()
		// OpenVPN rewrites the file in place, line by line. Without the last line, clients can be missing.
		if line == "END" {
			return status, nil
		}
		if err := parser.parseLine(line); err != nil {
			return nil, err
		}
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("the file is incomplete, it has no END line")
}

// lineParser adds the lines after the first one to a vpnStatus.
type lineParser interface {
	parseLine(line string) error
}

// newLineParser returns the parser for the format that starts with firstLine, or nil if it is unknown.
func newLineParser(firstLine string, status *vpnStatus) lineParser {
	switch {
	case firstLine == "OpenVPN CLIENT LIST":
		return &statusV1Parser{status: status}
	case strings.HasPrefix(firstLine, "TITLE,OpenVPN"):
		return &statusV2Parser{status: status, separator: ","}
	case strings.HasPrefix(firstLine, "TITLE\tOpenVPN"):
		return &statusV2Parser{status: status, separator: "\t"}
	case firstLine == "OpenVPN STATISTICS":
		return &statisticsParser{status: status}
	default:
		return nil
	}
}

func parseNumber(column, value string) (uint64, error) {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number in %q", column)
	}
	return n, nil
}
