// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/acceptfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/failuresfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/retransmitfunc"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func instanceFunctions(job collectorapi.RuntimeJob) []funcapi.FunctionConfig {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	var methods []funcapi.FunctionConfig
	if c.CollectTCPOutcomes {
		methods = failuresfunc.Methods(c.UpdateEvery)
	}
	if c.CollectTCPRetransmissions {
		methods = append(methods, retransmitfunc.Methods(c.UpdateEvery)...)
	}
	if c.CollectTCPAcceptOverflows {
		methods = append(methods, acceptfunc.Methods(c.UpdateEvery)...)
	}
	return methods
}

func methodHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	h := make(socketFunctions)
	if c.CollectTCPOutcomes {
		h.add(failuresfunc.Methods(c.UpdateEvery), failuresfunc.New(&c.outcomeView, c.UpdateEvery))
	}
	if c.CollectTCPRetransmissions {
		h.add(retransmitfunc.Methods(c.UpdateEvery), retransmitfunc.New(&c.retransmissionView, c.UpdateEvery))
	}
	if c.CollectTCPAcceptOverflows {
		h.add(acceptfunc.Methods(c.UpdateEvery), acceptfunc.New(&c.acceptOverflowView, c.UpdateEvery))
	}
	return h
}

type socketFunctions map[string]funcapi.RawMethodHandler

func (h socketFunctions) add(methods []funcapi.FunctionConfig, handler funcapi.RawMethodHandler) {
	for _, method := range methods {
		h[method.ID] = handler
	}
}

func (socketFunctions) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (socketFunctions) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (h socketFunctions) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if handler := h[req.Method]; handler != nil {
		return handler.HandleRaw(ctx, req)
	}
	return funcapi.NotFoundResponse(req.Method)
}

func (h socketFunctions) Cleanup(ctx context.Context) {
	for _, handler := range h {
		handler.Cleanup(ctx)
	}
}
