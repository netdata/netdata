// SPDX-License-Identifier: GPL-3.0-or-later

// Package nvmefunc serves the read-only NVMe Devices Function from the
// collector's latest collection. A request runs no nvme command.
package nvmefunc

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const methodDevices = "devices"

// FunctionName is the public Function name. It is flat (no "<module>:" prefix)
// so the UI lists it with the host's other system Functions, such as block-devices.
const FunctionName = "nvme-devices"

// Deps is what the Function needs from the collector.
type Deps interface {
	// CurrentSnapshot returns the latest published snapshot, or nil before the
	// first collection and after cleanup.
	CurrentSnapshot() *Snapshot
}

type router struct {
	deps Deps
}

func NewRouter(deps Deps) funcapi.MethodHandler {
	return &router{
		deps: deps,
	}
}

// Methods declares the Function. updateEvery is the module's default collection
// interval; a job may use another.
func Methods(updateEvery int) []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:           methodDevices,
		FunctionName: FunctionName,
		Name:         "NVMe Devices",
		UpdateEvery:  updateEvery,
		Help: fmt.Sprintf("Identity and health of the NVMe controllers Netdata monitors, from the latest collection "+
			"(every %d seconds unless the job sets update_every)", updateEvery),
		ResponseType: "table",
	}}
}

func (*router) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	if method != methodDevices {
		return nil, fmt.Errorf("unknown method: %s", method)
	}
	return nil, nil
}

func (*router) Cleanup(context.Context) {}

func (r *router) Handle(ctx context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != methodDevices {
		return funcapi.NotFoundResponse(method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "NVMe devices request canceled")
	}
	s := r.deps.CurrentSnapshot()
	if s == nil {
		return funcapi.UnavailableResponse("Waiting for the first NVMe collection")
	}
	return devicesResponse(s)
}
