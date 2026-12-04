// SPDX-License-Identifier: GPL-3.0-or-later

// Package ha composes the high availability plugin: the per-group module and the
// process-level status and takeover Functions, over the process registries that New
// creates.
package ha

import (
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/collector/group"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/netdata/netdata/go/plugins/plugin/ha/statusfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/takeoverfunc"
)

// Dependencies are the process inputs of the plugin.
type Dependencies struct {
	// StateDir is the Agent's persistent state directory; the plugin keeps its
	// files in its own subdirectory.
	StateDir string
	// MemberID is this Agent's unique ID (its machine GUID).
	MemberID string
	// MemberName is this Agent's host name.
	MemberName string
}

// Components separates the module registry from the process Functions.
type Components struct {
	Collectors collectorapi.Registry
	Functions  []funcapi.ProcessFunctionProvider
}

// New builds the plugin's components over one status registry shared by every
// group job and the Functions, and the listener and hand-off registries shared by
// every group job.
func New(deps Dependencies) Components {
	registry := status.NewRegistry()
	collectors := collectorapi.Registry{}
	collectors.Register("group", group.Creator(group.Dependencies{
		Registry: registry,
		StateDir: filepath.Join(deps.StateDir, "ha"),
		Member: status.Member{
			ID:   deps.MemberID,
			Name: deps.MemberName,
		},
		Listeners: group.NewListeners(),
		Handoffs:  group.NewHandoffs(),
	}))
	return Components{
		Collectors: collectors,
		Functions: []funcapi.ProcessFunctionProvider{
			{
				ID:         "ha",
				Functions:  statusfunc.Declarations,
				NewHandler: func() funcapi.MethodHandler { return statusfunc.New(registry) },
			},
			{
				ID:         "ha-takeover",
				Functions:  takeoverfunc.Declarations,
				NewHandler: func() funcapi.MethodHandler { return takeoverfunc.New(registry) },
			},
		},
	}
}
