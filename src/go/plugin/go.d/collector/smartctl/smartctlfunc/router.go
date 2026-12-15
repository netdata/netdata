// SPDX-License-Identifier: GPL-3.0-or-later

// Package smartctlfunc serves the SMART Disks and SMART Attributes Functions
// from the smartctl collector's last published snapshot. It never runs
// smartctl, so opening a table cannot wake a sleeping disk.
package smartctlfunc

import (
	"context"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
)

const (
	MethodDisks      = "disks"
	MethodAttributes = "attributes"

	// attributesFunction is the public name the Disks row link opens.
	attributesFunction = "smartctl:" + MethodAttributes

	paramDevice = "device"
	allDevices  = "all"
)

type Deps interface {
	CurrentSnapshot() *disks.Snapshot
}

type router struct {
	deps Deps
}

func NewRouter(deps Deps) funcapi.MethodHandler {
	return &router{
		deps: deps,
	}
}

func Methods(updateEvery int) []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		{
			ID:           MethodDisks,
			Name:         "SMART Disks",
			Help:         "Identity, health, reported problems and poll state of every monitored disk, from the last poll",
			UpdateEvery:  updateEvery,
			ResponseType: "table",
		},
		{
			ID:           MethodAttributes,
			Name:         "SMART Attributes",
			Help:         "ATA SMART attributes of the monitored disks with their failure thresholds, from the last device poll",
			UpdateEvery:  updateEvery,
			ResponseType: "table",
		},
	}
}

func (r *router) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	switch method {
	case MethodDisks:
		return nil, nil
	case MethodAttributes:
		return []funcapi.ParamConfig{deviceParam(r.deps.CurrentSnapshot())}, nil
	default:
		return nil, fmt.Errorf("unknown method: %s", method)
	}
}

func (*router) Cleanup(context.Context) {}

// deviceIDEscaper escapes the characters a request cannot carry in a selector
// value: arguments are split at spaces and values at commas. Device names can
// contain spaces, and device types such as megaraid,0 contain commas.
var deviceIDEscaper = strings.NewReplacer("%", "%25", ",", "%2C", " ", "%20")

// deviceID is the device selector value and the Key of a disk's row.
func deviceID(d disks.Disk) string { return deviceIDEscaper.Replace(d.Key) }

func (r *router) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != MethodDisks && method != MethodAttributes {
		return funcapi.NotFoundResponse(method)
	}
	if ctx.Err() != nil {
		return funcapi.ErrorResponse(499, "SMART request canceled")
	}
	s := r.deps.CurrentSnapshot()
	if s == nil {
		return funcapi.UnavailableResponse("Waiting for the first device scan")
	}
	if method == MethodDisks {
		return disksResponse(s)
	}
	return attributesResponse(s, params.GetOne(paramDevice))
}

// deviceParam selects the device whose attributes are shown. The Disks row
// link sets it from the row's Key. The devices belong to the selected job.
func deviceParam(s *disks.Snapshot) funcapi.ParamConfig {
	options := []funcapi.ParamOption{{ID: allDevices, Name: "All devices", Default: true}}
	if s != nil {
		for _, d := range s.Disks {
			options = append(options, funcapi.ParamOption{
				ID:   deviceID(d),
				Name: fmt.Sprintf("%s (%s)", d.Name, d.Type),
			})
		}
	}
	return funcapi.ParamConfig{
		ID:        paramDevice,
		Name:      "Device",
		Help:      "Show the attributes of one device",
		Selection: funcapi.ParamSelect,
		Options:   options,
		DependsOn: []string{funcapi.JobParamID},
	}
}
