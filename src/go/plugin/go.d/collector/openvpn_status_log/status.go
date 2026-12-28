// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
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

// readStatusFile reads the status file while OpenVPN does not write to it.
//
// OpenVPN rewrites the file in place, line by line, and cuts off the rest of the previous content at the end. A read in
// the middle gets a mix of both, which can look valid but miss a client. The whole rewrite takes a few milliseconds, so
// the content is complete if the last write was some time before the read. The clock of a network file system can be
// ahead of this host. The content is then complete if the file has not changed since the previous read.
func readStatusFile(ctx context.Context, path string) (*vpnStatus, error) {
	const (
		settleTime = 50 * time.Millisecond
		maxReads   = 5
	)

	var prevModTime time.Time
	for reads := 1; ; reads++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		start := time.Now()
		status, modTime, err := readStatusFileOnce(path)
		if start.Sub(modTime) >= settleTime || modTime.Equal(prevModTime) {
			return status, err
		}
		if reads == maxReads {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("read %s: the file keeps changing", path)
		}
		prevModTime = modTime

		select {
		case <-ctx.Done():
		case <-time.After(settleTime):
		}
	}
}

// readStatusFileOnce also returns the time of the last write to the file, as seen after the read.
func readStatusFileOnce(path string) (*vpnStatus, time.Time, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = file.Close() }()

	status, parseErr := parseStatus(file)

	info, err := file.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if parseErr != nil {
		return nil, info.ModTime(), fmt.Errorf("parse %s: %w", path, parseErr)
	}
	return status, info.ModTime(), nil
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
