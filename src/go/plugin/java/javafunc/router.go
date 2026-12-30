// SPDX-License-Identifier: GPL-3.0-or-later

// Package javafunc serves the Java applications Function from the current state
// of the host part. It never triggers a list or an attachment.
package javafunc

import (
	"context"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	methodApplications = "applications"

	// requiredAccess is SIGNED_ID | SAME_SPACE | SENSITIVE_DATA, as for the passive JVM table.
	requiredAccess = 0x13
)

type Deps interface {
	// Applications returns the known JVMs ordered by PID, or the reason why this
	// host cannot be monitored.
	Applications() ([]Application, error)
}

type router struct {
	deps Deps
}

// Provider makes the Function available with or without a job.
func Provider(deps Deps) funcapi.ProcessFunctionProvider {
	return funcapi.ProcessFunctionProvider{
		ID:         "java",
		Functions:  methods,
		NewHandler: func() funcapi.MethodHandler { return newRouter(deps) },
	}
}

func newRouter(deps Deps) funcapi.RawMethodHandler {
	return &router{
		deps: deps,
	}
}

func methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		{
			ID:           methodApplications,
			Help:         applicationsHelp,
			RequireCloud: true,
			RawRequest:   true,
			// Cloud switches to POST for v3. This snapshot only accepts GET requests.
			Version:        1,
			TimeoutSeconds: 5,
		},
	}
}

func (*router) Cleanup(context.Context) {}

func (*router) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*router) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (r *router) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	access, err := strconv.ParseUint(req.Permissions, 0, 32)
	switch {
	case req.Method != methodApplications:
		return funcapi.NotFoundResponse(req.Method)
	case err != nil || access&requiredAccess != requiredAccess:
		return funcapi.ErrorResponse(403, "Java Function request rejected")
	case req.HasPayload || len(req.Payload) != 0 || !validArgs(req.Args):
		return funcapi.ErrorResponse(400, "Java Function request rejected")
	case ctx.Err() != nil:
		return funcapi.UnavailableResponse("Java Function request canceled")
	}
	if len(req.Args) != 0 {
		return funcapi.RawResponse(applicationsInfo())
	}
	apps, err := r.deps.Applications()
	if err != nil {
		return funcapi.UnavailableResponse(err.Error())
	}
	return funcapi.RawResponse(applicationsTable(apps))
}

// validArgs accepts a data request without arguments and a metadata probe.
func validArgs(args []string) bool {
	if len(args) == 0 {
		return true
	}
	if args[0] != "info" {
		return false
	}

	// Cloud includes the selected time range on metadata probes even for live-only tables.
	seen := make(map[string]bool)
	for _, arg := range args[1:] {
		name, seconds, ok := strings.Cut(arg, ":")
		if !ok || (name != funcapi.ParamAfter && name != funcapi.ParamBefore) || seen[name] {
			return false
		}
		if _, err := strconv.ParseInt(seconds, 10, 64); err != nil {
			return false
		}
		seen[name] = true
	}
	return true
}
