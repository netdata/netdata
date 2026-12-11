// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package workload

import (
	"context"
	"errors"
)

func openScopeFeed(context.Context, func(classification), func(string, ...any)) (func(), error) {
	return nil, errors.New("process scope classification requires Linux")
}
