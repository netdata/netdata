// SPDX-License-Identifier: GPL-3.0-or-later

package model

import (
	"context"
)

type Discoverer interface {
	Discover(ctx context.Context, ch chan<- []TargetGroup)
}

// PipelineInfo identifies the pipeline a discoverer is created for.
type PipelineInfo struct {
	// Name is the pipeline name: the same across restarts, DynCfg edits and
	// configuration file moves.
	Name string
	// Source is the pipeline configuration source.
	Source string
}
