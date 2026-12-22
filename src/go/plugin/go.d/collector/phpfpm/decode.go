// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

func decodeJSON(r io.Reader) (*poolStatus, error) {
	var pool poolStatus
	if err := json.NewDecoder(r).Decode(&pool); err != nil {
		return nil, err
	}
	return &pool, nil
}

// decodeText reads the "key: value" lines of the pool, then those of each process after a line of asterisks.
func decodeText(r io.Reader) (*poolStatus, error) {
	var pool poolStatus
	setField := pool.setField
	empty := true

	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		empty = false

		if strings.HasPrefix(line, "***") {
			pool.Processes = append(pool.Processes, processStatus{})
			setField = pool.Processes[len(pool.Processes)-1].setField
			continue
		}

		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, errors.New("not a PHP-FPM status page in text format")
		}
		setField(strings.TrimSpace(key), strings.TrimSpace(value))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if empty {
		return nil, errors.New("empty PHP-FPM status page")
	}

	return &pool, nil
}

func (s *poolStatus) setField(key, value string) {
	switch key {
	case "active processes":
		s.ActiveProcesses = parseInt(value)
	case "max active processes":
		s.MaxActiveProcesses = parseInt(value)
	case "idle processes":
		s.IdleProcesses = parseInt(value)
	case "accepted conn":
		s.AcceptedConns = parseInt(value)
	case "max children reached":
		s.MaxChildrenReached = parseInt(value)
	case "slow requests":
		s.SlowRequests = parseInt(value)
	}
}

func (s *processStatus) setField(key, value string) {
	switch key {
	case "state":
		s.State = value
	case "request duration":
		s.RequestDuration = requestDuration(parseInt(value))
	case "last request cpu":
		s.LastRequestCPU = parseFloat(value)
	case "last request memory":
		s.LastRequestMemory = parseInt(value)
	}
}

// parseInt returns zero for a value that is not a number or does not fit.
func parseInt(s string) int64 {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}
