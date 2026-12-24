// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type clientInfo struct {
	commonName     string
	bytesReceived  int64
	bytesSent      int64
	connectedSince int64
}

func parse(ctx context.Context, path string) ([]clientInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, statusFileError("open", err)
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	if !sc.Scan() && sc.Err() != nil {
		return nil, statusFileError("read", sc.Err())
	}
	line := sc.Text()
	var clients []clientInfo
	switch {
	case line == "OpenVPN CLIENT LIST":
		clients = parseV1(sc)
	case strings.HasPrefix(line, "TITLE,OpenVPN"), strings.HasPrefix(line, "TITLE\tOpenVPN"):
		clients, err = parseV2V3(sc)
		if err != nil {
			return nil, err
		}
	case line == "OpenVPN STATISTICS":
		clients = parseStaticKey(sc)
	default:
		return nil, errors.New("invalid OpenVPN status log header")
	}
	if err := sc.Err(); err != nil {
		return nil, statusFileError("read", err)
	}
	return clients, ctx.Err()
}

func statusFileError(op string, err error) error {
	// Keep the underlying cause without exposing the configured path.
	if e, ok := err.(*os.PathError); ok {
		err = e.Err
	}
	return fmt.Errorf("%s OpenVPN status log: %w", op, err)
}

func parseV1(sc *bufio.Scanner) []clientInfo {
	// https://github.com/OpenVPN/openvpn/blob/d5315a5d7400a26f1113bbc44766d49dd0c3688f/src/openvpn/multi.c#L836
	var clients []clientInfo

	for sc.Scan() {
		if !strings.HasPrefix(sc.Text(), "Common Name") {
			continue
		}
		for sc.Scan() && !strings.HasPrefix(sc.Text(), "ROUTING TABLE") {
			parts := strings.Split(sc.Text(), ",")
			if len(parts) != 5 {
				continue
			}

			name := parts[0]
			bytesRx, _ := strconv.ParseInt(parts[2], 10, 64)
			bytesTx, _ := strconv.ParseInt(parts[3], 10, 64)
			connSince, err := time.ParseInLocation(time.DateTime, parts[4], time.Local)
			if err != nil {
				connSince, _ = time.ParseInLocation("Mon Jan 2 15:04:05 2006", parts[4], time.Local)
			}

			clients = append(clients, clientInfo{
				commonName:     name,
				bytesReceived:  bytesRx,
				bytesSent:      bytesTx,
				connectedSince: connSince.Unix(),
			})
		}
		break
	}
	return clients
}

type clientColumns struct {
	width          int
	commonName     int
	bytesReceived  int
	bytesSent      int
	connectedSince int
}

func parseClientColumns(header, sep string) (clientColumns, error) {
	// CLIENT_LIST occupies field zero in each row. Zero therefore means absent.
	cols := clientColumns{width: 1}
	indexes := map[string]*int{
		"Common Name":              &cols.commonName,
		"Bytes Received":           &cols.bytesReceived,
		"Bytes Sent":               &cols.bytesSent,
		"Connected Since (time_t)": &cols.connectedSince,
	}
	for name := range strings.SplitSeq(header, sep) {
		if index := indexes[name]; index != nil {
			if *index != 0 {
				return clientColumns{}, fmt.Errorf("duplicate %q in OpenVPN client header", name)
			}
			*index = cols.width
		}
		cols.width++
	}
	if cols.commonName == 0 || cols.bytesReceived == 0 || cols.bytesSent == 0 {
		return clientColumns{}, errors.New("OpenVPN client header lacks common name or traffic columns")
	}
	return cols, nil
}

func parseV2V3(sc *bufio.Scanner) ([]clientInfo, error) {
	// https://github.com/OpenVPN/openvpn/blob/fa51f369c51806271a75be813169e368dc13885d/src/openvpn/multi.c#L884
	sep := ","
	if strings.HasPrefix(sc.Text(), "TITLE\t") {
		sep = "\t"
	}

	var clients []clientInfo
	var cols clientColumns
	for sc.Scan() {
		line := sc.Text()
		record, rest, _ := strings.Cut(line, sep)
		switch record {
		case "HEADER":
			table, header, _ := strings.Cut(rest, sep)
			if table != "CLIENT_LIST" {
				continue
			}
			var err error
			cols, err = parseClientColumns(header, sep)
			if err != nil {
				return nil, err
			}
		case "CLIENT_LIST":
			if cols.width == 0 {
				return nil, errors.New("OpenVPN client row before client header")
			}
			parts := strings.Split(line, sep)
			if len(parts) != cols.width {
				return nil, fmt.Errorf("OpenVPN client row has %d fields, header declares %d", len(parts), cols.width)
			}
			bytesRx, err := strconv.ParseInt(parts[cols.bytesReceived], 10, 64)
			if err != nil || bytesRx < 0 {
				return nil, errors.New("invalid Bytes Received in OpenVPN client row")
			}
			bytesTx, err := strconv.ParseInt(parts[cols.bytesSent], 10, 64)
			if err != nil || bytesTx < 0 {
				return nil, errors.New("invalid Bytes Sent in OpenVPN client row")
			}
			var connSince int64
			if cols.connectedSince != 0 {
				connSince, _ = strconv.ParseInt(parts[cols.connectedSince], 10, 64)
			}
			clients = append(clients, clientInfo{
				commonName:     parts[cols.commonName],
				bytesReceived:  bytesRx,
				bytesSent:      bytesTx,
				connectedSince: connSince,
			})
		}
	}
	if cols.width == 0 && sc.Err() == nil {
		return nil, errors.New("missing OpenVPN client header")
	}
	return clients, nil
}

func parseStaticKey(sc *bufio.Scanner) []clientInfo {
	// https://github.com/OpenVPN/openvpn/blob/d5315a5d7400a26f1113bbc44766d49dd0c3688f/src/openvpn/sig.c#L283
	var info clientInfo
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "TCP/UDP") {
			continue
		}
		i := strings.IndexByte(line, ',')
		if i == -1 || len(line) == i {
			continue
		}
		bytes, _ := strconv.ParseInt(line[i+1:], 10, 64)
		switch line[:i] {
		case "TCP/UDP read bytes":
			info.bytesReceived += bytes
		case "TCP/UDP write bytes":
			info.bytesSent += bytes
		}
	}
	return []clientInfo{info}
}
