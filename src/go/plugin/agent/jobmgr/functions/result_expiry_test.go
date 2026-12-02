// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/stretchr/testify/require"
)

const resultExpiryTestNow = 1_800_000_000

func TestFunctionResponseExpiryThroughKernel(t *testing.T) {
	const expires = resultExpiryTestNow + 5
	rawSample := fmt.Sprintf(`{"expires":%d,"status":200}`, expires)
	sample := &funcapi.FunctionResponse{
		Expiry:      expires,
		RawResponse: map[string]any{"expires": expires, "status": 200},
	}
	cases := map[string]struct {
		response *funcapi.FunctionResponse
		status   int
		expiry   int64
		rawJSON  string
	}{
		"raw-sample": {
			response: sample,
			status:   200,
			expiry:   expires,
			rawJSON:  rawSample,
		},
		"raw-opt-in-without-json-expiry": {
			response: &funcapi.FunctionResponse{
				Status:      503,
				Expiry:      expires,
				RawResponse: map[string]any{"status": 202},
			},
			status:  202,
			expiry:  expires,
			rawJSON: `{"status":202}`,
		},
		"raw-omitted": {
			response: funcapi.RawResponse(map[string]any{"expires": expires, "status": 200}),
			status:   200,
			expiry:   resultExpiryTestNow,
			rawJSON:  rawSample,
		},
		"raw-error": {
			response: &funcapi.FunctionResponse{
				Expiry:      expires,
				RawResponse: map[string]any{"status": float64(503), "message": "no sample"},
			},
			status:  503,
			expiry:  resultExpiryTestNow,
			rawJSON: `{"message":"no sample","status":503}`,
		},
		"raw-error-use-number": {
			response: &funcapi.FunctionResponse{
				Expiry:      expires,
				RawResponse: map[string]any{"status": json.Number("503")},
			},
			status:  503,
			expiry:  resultExpiryTestNow,
			rawJSON: `{"status":503}`,
		},
		"raw-number-without-opt-in": {
			response: funcapi.RawResponse(map[string]any{"status": json.Number("503")}),
			status:   200,
			expiry:   resultExpiryTestNow,
			rawJSON:  `{"status":503}`,
		},
		"raw-invalid-opt-in-status": {
			response: &funcapi.FunctionResponse{Expiry: expires, RawResponse: map[string]any{"status": "ok"}},
			status:   500,
			expiry:   resultExpiryTestNow,
			rawJSON:  `{"errorMessage":"module returned invalid raw response status","status":500}`,
		},
		"managed-opt-in": {
			response: &funcapi.FunctionResponse{Expiry: expires},
			status:   200,
			expiry:   expires,
		},
		"managed-negative-expiry": {
			response: &funcapi.FunctionResponse{Expiry: -1},
			status:   200,
			expiry:   resultExpiryTestNow,
		},
		"managed-error": {
			response: &funcapi.FunctionResponse{Status: 500, Expiry: expires},
			status:   500,
			expiry:   resultExpiryTestNow,
		},
	}
	entered := make(chan struct{})
	h := newManagedInfoHarness(t, funcapi.FunctionConfig{ID: "sample", RawRequest: true}, "single",
		func(ctx context.Context, _ string, request funcapi.RawMethodRequest) *funcapi.FunctionResponse {
			if request.Args[0] == "cancelled" {
				close(entered)
				<-ctx.Done()
				return sample
			}
			return cases[request.Args[0]].response
		})
	kernel, output := newResultExpiryTestKernel(t, h.catalog)
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, kernel.Submit(ctx, jobmgr.Request{
				UID:    name,
				Route:  h.route,
				Args:   []string{name},
				Source: lifecycle.SourceFunction,
			}))

			payload := awaitResultExpiryTestFrame(t, ctx, output, name, test.status, test.expiry)
			if test.rawJSON != "" {
				require.Equal(t, test.rawJSON, payload)
				return
			}
			var managed map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(payload), &managed))
			require.NotContains(t, managed, "expires")
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, kernel.Submit(ctx, jobmgr.Request{
			UID:    "cancelled",
			Route:  h.route,
			Args:   []string{"cancelled"},
			Source: lifecycle.SourceFunction,
		}))
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("handler did not start")
		}

		require.NoError(t, kernel.Cancel(ctx, "cancelled"))
		payload := awaitResultExpiryTestFrame(t, ctx, output, "cancelled", 499, resultExpiryTestNow)
		require.Equal(t, `{"errorMessage":"Request cancelled.","status":499}`, payload)
	})
}

type resultExpiryTestClock struct{ lifecycle.RealClock }

func (resultExpiryTestClock) Now() time.Time {
	return time.Unix(resultExpiryTestNow, 0)
}

type resultExpiryTestOutput chan string

func (output resultExpiryTestOutput) Write(payload []byte) (int, error) {
	output <- string(payload)
	return len(payload), nil
}

func newResultExpiryTestKernel(t *testing.T, catalog *Catalog) (*jobmgr.CommandKernel, <-chan string) {
	t.Helper()
	clock := resultExpiryTestClock{}
	run, err := lifecycle.NewRunSupervisor(1, clock, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = run.FinishShutdown() })
	uids := lifecycle.NewUIDLedger()
	output := make(resultExpiryTestOutput, 8)
	frames, err := lifecycle.NewFrameOwner(output)
	require.NoError(t, err)
	tasks, err := lifecycle.NewTaskSupervisor(frames)
	require.NoError(t, err)
	kernel, err := jobmgr.NewCommandKernel(
		run, uids, tasks, frames, clock,
		testRunShutdownBarrierFunc(func(context.Context, uint64) error { return nil }),
		testRunFinalizerFunc(func(context.Context, uint64) error { return nil }),
		catalog,
	)
	require.NoError(t, err)
	require.NoError(t, run.OpenAdmission())
	require.NoError(t, kernel.Start(context.Background()))
	t.Cleanup(func() {
		kernel.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, kernel.Wait(ctx))
		require.True(t, catalog.LifecycleDrained())
		require.Empty(t, output, "unexpected extra frame")
		closeCleanupIntegrationUIDs(t, uids)
	})
	return kernel, output
}

func awaitResultExpiryTestFrame(
	t *testing.T,
	ctx context.Context,
	output <-chan string,
	uid string,
	status int,
	expires int64,
) string {
	t.Helper()
	var frame string
	select {
	case frame = <-output:
	case <-ctx.Done():
		t.Fatal("result frame did not arrive")
	}
	header, body, ok := strings.Cut(frame, "\n")
	require.True(t, ok)
	require.Equal(t, fmt.Sprintf("FUNCTION_RESULT_BEGIN %s %d application/json %d", uid, status, expires), header)
	payload, ok := strings.CutSuffix(body, "\nFUNCTION_RESULT_END\n\n")
	require.True(t, ok)
	return payload
}
