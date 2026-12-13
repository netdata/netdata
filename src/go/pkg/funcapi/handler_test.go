// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// mockHandler implements MethodHandler for testing.
type mockHandler struct {
	methods      []FunctionConfig
	methodParams []ParamConfig
	response     *FunctionResponse
}

func (m *mockHandler) Methods() []FunctionConfig {
	return m.methods
}

func (m *mockHandler) MethodParams(ctx context.Context, method string) ([]ParamConfig, error) {
	return m.methodParams, nil
}

func (m *mockHandler) Handle(ctx context.Context, method string, params ResolvedParams) *FunctionResponse {
	return m.response
}

func (m *mockHandler) Cleanup(ctx context.Context) {}

func TestMethodHandler_Interface(t *testing.T) {
	// Verify mockHandler implements MethodHandler
	var _ MethodHandler = &mockHandler{}

	h := &mockHandler{
		methods:  []FunctionConfig{{ID: "test", Name: "Test"}},
		response: &FunctionResponse{Status: 200},
	}

	assert.Len(t, h.Methods(), 1)
	assert.Equal(t, "test", h.Methods()[0].ID)

	params, err := h.MethodParams(context.Background(), "test")
	assert.NoError(t, err)
	assert.Nil(t, params)

	resp := h.Handle(context.Background(), "test", nil)
	assert.Equal(t, 200, resp.Status)
}

func TestErrorResponse(t *testing.T) {
	resp := ErrorResponse(500, "error: %s", "test")

	assert.Equal(t, 500, resp.Status)
	assert.Equal(t, "error: test", resp.Message)
}

func TestErrorResponse_NoArgs(t *testing.T) {
	resp := ErrorResponse(400, "bad request")

	assert.Equal(t, 400, resp.Status)
	assert.Equal(t, "bad request", resp.Message)
}

func TestNotFoundResponse(t *testing.T) {
	resp := NotFoundResponse("my-method")

	assert.Equal(t, 404, resp.Status)
	assert.Contains(t, resp.Message, "my-method")
}

func TestUnavailableResponse(t *testing.T) {
	resp := UnavailableResponse("data not ready")

	assert.Equal(t, 503, resp.Status)
	assert.Equal(t, "data not ready", resp.Message)
}

func TestInternalErrorResponse(t *testing.T) {
	resp := InternalErrorResponse("failed: %v", "connection refused")

	assert.Equal(t, 500, resp.Status)
	assert.Equal(t, "failed: connection refused", resp.Message)
}

func TestWithMethodTimeout(t *testing.T) {
	for name, test := range map[string]struct {
		handler      MethodHandler
		wantDeadline time.Duration // from now; 0: the parent deadline
	}{
		"handler without the extension": {handler: &mockHandler{}},
		"zero timeout":                  {handler: timeoutHandler{mockHandler: &mockHandler{}, timeout: 0}},
		"negative timeout":              {handler: timeoutHandler{mockHandler: &mockHandler{}, timeout: -time.Second}},
		"shorter than the parent":       {handler: timeoutHandler{mockHandler: &mockHandler{}, timeout: time.Second}, wantDeadline: time.Second},
		"longer than the parent":        {handler: timeoutHandler{mockHandler: &mockHandler{}, timeout: time.Hour}},
	} {
		t.Run(name, func(t *testing.T) {
			parentDeadline := time.Now().Add(10 * time.Second)
			parent, cancelParent := context.WithDeadline(context.Background(), parentDeadline)
			defer cancelParent()

			before := time.Now()
			ctx, cancel := WithMethodTimeout(parent, test.handler, "events")
			after := time.Now()
			defer cancel()

			deadline, ok := ctx.Deadline()
			assert.True(t, ok)
			if test.wantDeadline == 0 {
				assert.Equal(t, parentDeadline, deadline)
			} else {
				assert.False(t, deadline.Before(before.Add(test.wantDeadline)), "deadline %s", deadline)
				assert.False(t, deadline.After(after.Add(test.wantDeadline)), "deadline %s", deadline)
			}
			cancel()
			assert.NoError(t, parent.Err(), "cancel does not end the parent request")
		})
	}
}

func TestWithMethodTimeoutPassesMethod(t *testing.T) {
	var got string
	h := timeoutHandler{mockHandler: &mockHandler{}, timeout: time.Second, seen: &got}
	_, cancel := WithMethodTimeout(context.Background(), h, "events")
	defer cancel()
	assert.Equal(t, "events", got)
}

type timeoutHandler struct {
	*mockHandler
	timeout time.Duration
	seen    *string
}

func (h timeoutHandler) MethodTimeout(method string) time.Duration {
	if h.seen != nil {
		*h.seen = method
	}
	return h.timeout
}
