// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var errNoJails = errors.New("no active jails")

type jailStatus struct {
	name   string
	failed int64 // addresses with recent failed attempts that are not banned
	banned int64 // addresses
}

// parseJailNames reads the output of "fail2ban-client status".
func parseJailNames(output []byte) ([]string, error) {
	list, ok := statusField(output, "Jail list")
	if !ok {
		return nil, errors.New(`no "Jail list" in the fail2ban-client output`)
	}
	if list == "" {
		return nil, errNoJails
	}
	// A name can have spaces and commas. One with ", " inside looks like two jails here.
	return strings.Split(list, ", "), nil
}

// parseJailStatus reads the output of "fail2ban-client status <jail>".
func parseJailStatus(name string, output []byte) (jailStatus, error) {
	failed, err := statusCount(output, "Currently failed")
	if err != nil {
		return jailStatus{}, err
	}
	banned, err := statusCount(output, "Currently banned")
	if err != nil {
		return jailStatus{}, err
	}
	return jailStatus{
		name:   name,
		failed: failed,
		banned: banned,
	}, nil
}

func statusCount(output []byte, field string) (int64, error) {
	value, ok := statusField(output, field)
	if !ok {
		return 0, fmt.Errorf("no %q in the fail2ban-client output", field)
	}
	count, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", field, err)
	}
	return count, nil
}

// statusField returns the value of the first line with the field, such as "|- Currently banned:	30".
func statusField(output []byte, field string) (string, bool) {
	for line := range bytes.Lines(output) {
		if _, value, ok := bytes.Cut(line, []byte(field+":")); ok {
			// Spaces stay: they can be part of a jail name.
			return string(bytes.Trim(value, "\t\r\n")), true
		}
	}
	return "", false
}
