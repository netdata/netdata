// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package process

import (
	"context"
	"errors"
)

func openScopeFeed(context.Context, func(string, ...any)) (*scopeFeed, error) {
	return nil, errors.New("process scope classification requires Linux")
}
