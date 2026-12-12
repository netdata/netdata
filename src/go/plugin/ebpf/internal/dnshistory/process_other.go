// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package dnshistory

import (
	"context"
	"errors"
)

func launchHistory(context.Context) (*companion, error) {
	return nil, errors.New("DNS history companion requires Linux")
}
