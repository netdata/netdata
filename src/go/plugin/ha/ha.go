// SPDX-License-Identifier: GPL-3.0-or-later

// Package ha composes the high availability plugin: the per-group module and the process-level status and operator
// Functions, over the status registry and the collection ownership service that New creates.
package ha

import (
	"log/slog"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/composition"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/collector/group"
	"github.com/netdata/netdata/go/plugins/plugin/ha/controlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/netdata/netdata/go/plugins/plugin/ha/statusfunc"
)

// Dependencies are the process inputs of the plugin.
type Dependencies struct {
	// StateDir is the Agent's persistent state directory; the plugin keeps its files in its own subdirectory.
	StateDir string
	// MemberID is this Agent's unique ID (its machine GUID).
	MemberID string
	// MemberName is this Agent's host name.
	MemberName string
	// RunDir is the Agent's run directory, as the Agent exports it (netipcenv.RunDir); the collection ownership
	// endpoint lives there.
	RunDir string
	// AuthToken authenticates local plugins on the endpoint (netipcenv.AuthToken). AuthTokenErr, when set, means
	// the token is not available, and the endpoint is not served.
	AuthToken    uint64
	AuthTokenErr error
}

// Components separates the module registry from the process Functions and services.
type Components struct {
	Collectors collectorapi.Registry
	Functions  []funcapi.ProcessFunctionProvider
	Services   []composition.ProcessService

	// DynCfgSection places the groups in their own Dynamic Configuration
	// section, /collectors/ha/HighAvailability: they are not collectors.
	DynCfgSection string

	// DisableVnodes leaves out the plugin's virtual nodes: groups report into
	// none, so the dashboard shows no ha entry under Virtual nodes.
	DisableVnodes bool
}

// New builds the plugin's components over one status registry shared by every group job and the Functions, and one
// ownership service that every group job registers with. The group module keeps the state its jobs share in the
// process itself.
func New(deps Dependencies) Components {
	registry := status.NewRegistry()
	ownership := ownersvc.New(ownersvc.Endpoint{
		RunDir:    deps.RunDir,
		AuthToken: deps.AuthToken,
		Err:       deps.AuthTokenErr,
	}, logger.New().With(slog.String("component", "collection ownership")))
	const groupModule = "group"
	collectors := collectorapi.Registry{}
	collectors.Register(groupModule, group.Creator(group.Dependencies{
		Registry: registry,
		StateDir: filepath.Join(deps.StateDir, "ha"),
		Member: status.Identity{
			ID:   deps.MemberID,
			Name: deps.MemberName,
		},
		Ownership: ownership,
	}))
	return Components{
		Collectors:    collectors,
		DynCfgSection: "HighAvailability",
		DisableVnodes: true,
		Functions: []funcapi.ProcessFunctionProvider{
			{
				ID:               "ha",
				RunningJobModule: groupModule,
				Functions:        statusfunc.Declarations,
				NewHandler:       func() funcapi.MethodHandler { return statusfunc.New(registry) },
			},
			{
				ID:               "ha-control",
				RunningJobModule: groupModule,
				Functions:        controlfunc.Declarations,
				NewHandler:       func() funcapi.MethodHandler { return controlfunc.New(registry) },
			},
		},
		Services: []composition.ProcessService{ownership},
	}
}
