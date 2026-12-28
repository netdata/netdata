// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// stateCodes maps the numeric states SQL Server reports to dimension names.
type stateCodes []stateCode

type stateCode struct {
	code int64
	name string
}

var databaseStates = stateCodes{
	{0, "online"},
	{1, "restoring"},
	{2, "recovering"},
	{3, "pending"},
	{4, "suspect"},
	{5, "emergency"},
	{6, "offline"},
}

var replicationStates = stateCodes{
	{1, "started"},
	{2, "succeeded"},
	{3, "in_progress"},
	{4, "idle"},
	{5, "retrying"},
	{6, "failed"},
}

// The availability group queries replace NULL with -1. A code without a name sets no state.
var (
	agSyncHealthStates   = stateCodes{{0, "not_healthy"}, {1, "partially_healthy"}, {2, "healthy"}}
	agReplicaRoles       = stateCodes{{0, "resolving"}, {1, "primary"}, {2, "secondary"}, {-1, "unknown"}}
	agReplicaConnStates  = stateCodes{{0, "disconnected"}, {1, "connected"}, {-1, "unknown"}}
	agDatabaseSyncStates = stateCodes{
		{0, "not_synchronizing"},
		{1, "synchronizing"},
		{2, "synchronized"},
		{3, "reverting"},
		{4, "initializing"},
	}
	agSuspensionStates = stateCodes{{0, "active"}, {1, "suspended"}}
	agFailoverStates   = stateCodes{{0, "not_ready"}, {1, "ready"}}
	agJoinedStates     = stateCodes{{0, "not_joined"}, {1, "joined"}}
	agQuorumStates     = stateCodes{{0, "unknown"}, {1, "normal"}, {2, "forced"}}
	agMemberStates     = stateCodes{{0, "down"}, {1, "up"}}
)

// replicationWarnings are the flags of the replication warning mask, lowest bit first.
var replicationWarnings = []string{
	"expiration",
	"latency",
	"merge_expiration",
	"merge_slow_duration",
	"merge_fast_duration",
	"merge_fast_speed",
	"merge_slow_speed",
}

func (s stateCodes) names() []string {
	names := make([]string, 0, len(s))
	for _, state := range s {
		names = append(names, state.name)
	}
	return names
}

func (s stateCodes) point(code int64) metrix.StateSetPoint {
	for _, state := range s {
		if state.code == code {
			return activeState(state.name)
		}
	}
	return metrix.StateSetPoint{}
}

// activeState sets one state. Every other declared state is reported as inactive.
func activeState(name string) metrix.StateSetPoint {
	return metrix.StateSetPoint{
		States: map[string]bool{name: true},
	}
}

func replicationWarningPoint(mask int64) metrix.StateSetPoint {
	states := make(map[string]bool, len(replicationWarnings))
	for bit, name := range replicationWarnings {
		states[name] = mask&(1<<bit) != 0
	}
	return metrix.StateSetPoint{
		States: states,
	}
}
