// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"context"
	"fmt"
	"time"
)

// MethodHandler defines the interface for handling Function method requests.
// Functions are declared by collector creators or process providers; this interface handles requests.
//
// Example implementation:
//
//	type funcTopQueries struct {
//	    db *sql.DB
//	}
//
//	func (f *funcTopQueries) MethodParams(ctx context.Context, method string) ([]ParamConfig, error) {
//	    return nil, nil // or return dynamic params from database
//	}
//
//	func (f *funcTopQueries) Handle(ctx context.Context, method string, params ResolvedParams) *FunctionResponse {
//	    // query database and build response
//	}
//
// The framework calls one handler for several requests at the same time. The handler should return soon after its
// context ends. If it is still running 15 seconds after its request was cancelled or timed out, the framework answers
// new requests to the handler with 503 until it returns. A panic closes the handler for good.
type MethodHandler interface {
	// MethodParams returns dynamic params for a method.
	// Return nil to use static params from FunctionConfig.RequiredParams.
	// It is also called for structured info with an explicit job on shared selectable Functions,
	// and for bound structured info when FunctionConfig.DynamicInfo is enabled.
	// Info does not call Handle or validate secondary selector values.
	// RawRequest methods use HandleRaw instead.
	// The context should be used for timeout/cancellation of database queries.
	MethodParams(ctx context.Context, method string) ([]ParamConfig, error)

	// Handle processes a method request and returns the response.
	// The context should be used for timeout/cancellation of database queries.
	Handle(ctx context.Context, method string, params ResolvedParams) *FunctionResponse

	// Cleanup releases any resources held by the handler.
	// Called when the owning job or run generation is stopped.
	// Injected process stores remain caller-owned.
	Cleanup(ctx context.Context)
}

// MethodTimeoutHandler is an optional MethodHandler extension that gives every request for a method one time budget.
// When MethodTimeout returns a positive duration, the Functions controller runs MethodParams, parameter validation and
// Handle under one context, which ends when that duration has passed or earlier, when the request ends; a raw-request
// method runs only HandleRaw under it. If the duration passes while MethodParams runs, the controller answers 504
// without validating the request or calling Handle.
//
// Implement it when MethodParams queries the source: discovering the parameters and returning the data then share the
// method's budget instead of each taking its own.
type MethodTimeoutHandler interface {
	MethodHandler
	// MethodTimeout returns the time budget of one request for method, or 0 to keep the request deadline.
	MethodTimeout(method string) time.Duration
}

// WithMethodTimeout bounds ctx by the MethodTimeout of handler for method when handler implements
// MethodTimeoutHandler and the timeout is positive, and returns ctx unchanged otherwise. The caller MUST call cancel.
func WithMethodTimeout(ctx context.Context, handler MethodHandler, method string) (context.Context, context.CancelFunc) {
	h, ok := handler.(MethodTimeoutHandler)
	if !ok {
		return ctx, func() {}
	}
	timeout := h.MethodTimeout(method)
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// RawMethodRequest is the complete Function request for methods that cannot be
// represented as predeclared selector parameters.
type RawMethodRequest struct {
	Method      string
	Info        bool
	Args        []string
	HasPayload  bool // True for a FUNCTION_PAYLOAD frame, even when the body is empty.
	Payload     []byte
	ContentType string
	Timeout     time.Duration
	Permissions string
	Source      string
}

// RawMethodHandler handles methods whose request/response contract is owned by
// the collector or an embedded domain API instead of funcapi's table wrapper.
type RawMethodHandler interface {
	MethodHandler
	HandleRaw(ctx context.Context, req RawMethodRequest) *FunctionResponse
}

// ErrorResponse creates an error FunctionResponse.
func ErrorResponse(status int, format string, args ...any) *FunctionResponse {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &FunctionResponse{
		Status:  status,
		Message: msg,
	}
}

// NotFoundResponse returns a 404 response for unknown methods.
func NotFoundResponse(method string) *FunctionResponse {
	return &FunctionResponse{
		Status:  404,
		Message: "unknown method: " + method,
	}
}

// UnavailableResponse returns a 503 response when data is not yet available.
func UnavailableResponse(msg string) *FunctionResponse {
	return &FunctionResponse{
		Status:  503,
		Message: msg,
	}
}

// InternalErrorResponse returns a 500 response for internal errors.
func InternalErrorResponse(format string, args ...any) *FunctionResponse {
	return &FunctionResponse{
		Status:  500,
		Message: fmt.Sprintf(format, args...),
	}
}

// RawResponse returns a complete Function response envelope.
func RawResponse(resp map[string]any) *FunctionResponse {
	return &FunctionResponse{
		RawResponse: resp,
	}
}
