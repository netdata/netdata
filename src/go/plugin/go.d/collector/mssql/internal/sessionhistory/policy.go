// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Limits of a stream, unless the job says otherwise.
const (
	DefaultMaxSize     = 2 << 30
	DefaultMaxDuration = 30 * 24 * time.Hour
)

// DefaultPolicy returns the default limits.
func DefaultPolicy() eventjournal.Policy {
	policy, _ := eventjournal.RetentionConfig{
		MaxDuration: new(DefaultMaxDuration.String()),
	}.Policy(DefaultMaxSize)
	return policy
}
