// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/freeradius/api"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {},
		"no address": {
			prepare: func(c *Collector) { c.Address = "" },
			wantErr: true,
		},
		"no port": {
			prepare: func(c *Collector) { c.Port = 0 },
			wantErr: true,
		},
		"no secret": {
			prepare: func(c *Collector) { c.Secret = "" },
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_ChartTemplate(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
	collecttest.NewChartEngine(t, c)
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.client = mockClient{status: sampleStatus()}
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	want := map[string]float64{
		"access_requests_total":               1,
		"access_accepts_total":                2,
		"access_rejects_total":                3,
		"access_challenges_total":             4,
		"auth_responses_total":                5,
		"auth_duplicate_requests_total":       6,
		"auth_malformed_requests_total":       7,
		"auth_invalid_requests_total":         8,
		"auth_dropped_requests_total":         9,
		"auth_unknown_types_total":            10,
		"accounting_requests_total":           11,
		"accounting_responses_total":          12,
		"acct_duplicate_requests_total":       13,
		"acct_malformed_requests_total":       14,
		"acct_invalid_requests_total":         15,
		"acct_dropped_requests_total":         16,
		"acct_unknown_types_total":            17,
		"proxy.access_requests_total":         18,
		"proxy.access_accepts_total":          19,
		"proxy.access_rejects_total":          20,
		"proxy.access_challenges_total":       21,
		"proxy.auth_responses_total":          22,
		"proxy.auth_duplicate_requests_total": 23,
		"proxy.auth_malformed_requests_total": 24,
		"proxy.auth_invalid_requests_total":   25,
		"proxy.auth_dropped_requests_total":   26,
		"proxy.auth_unknown_types_total":      27,
		"proxy.accounting_requests_total":     28,
		"proxy.accounting_responses_total":    29,
		"proxy.acct_duplicate_requests_total": 30,
		"proxy.acct_malformed_requests_total": 31,
		"proxy.acct_invalid_requests_total":   32,
		"proxy.acct_dropped_requests_total":   33,
		"proxy.acct_unknown_types_total":      34,
	}

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	reader := c.MetricStore().Read()
	for name := range want {
		meta, ok := reader.SeriesMeta(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, metrix.MetricKindCounter, meta.Kind, name)
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_StatusErrorAndRecovery(t *testing.T) {
	c := New()
	c.client = mockClient{status: sampleStatus()}
	before, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	statusErr := errors.New("status request failed")
	c.client = mockClient{err: statusErr}
	require.ErrorIs(t, c.Check(t.Context()), statusErr)

	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, statusErr)
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.Equal(t, uint64(1), meta.LastSuccessSeq)

	// An idle server can return a successful response with all totals at zero.
	c.client = mockClient{status: &api.Status{}}
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := make(map[string]float64, len(before))
	for name := range before {
		want[name] = 0
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_StatusCancellation(t *testing.T) {
	for _, name := range []string{"check", "collect"} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer conn.Close()

			c := New()
			c.Port = conn.LocalAddr().(*net.UDPAddr).Port
			c.Timeout = confopt.Duration(time.Minute)
			require.NoError(t, c.Init(t.Context()))

			run := c.Check
			if name == "collect" {
				store, ok := metrix.AsCycleManagedStore(c.MetricStore())
				require.True(t, ok)
				cycle := store.CycleController()
				cycle.BeginCycle()
				defer cycle.AbortCycle()
				run = c.Collect
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()

			// Wait for the real Status-Server request, then cancel while the client awaits a reply.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err = conn.ReadFromUDP(make([]byte, 512))
			require.NoError(t, err)
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("status request did not stop on cancellation")
			}
		})
	}
}

type mockClient struct {
	status *api.Status
	err    error
}

func (m mockClient) Status(context.Context) (*api.Status, error) {
	return m.status, m.err
}

func sampleStatus() *api.Status {
	return &api.Status{
		AccessRequests:             1,
		AccessAccepts:              2,
		AccessRejects:              3,
		AccessChallenges:           4,
		AuthResponses:              5,
		AuthDuplicateRequests:      6,
		AuthMalformedRequests:      7,
		AuthInvalidRequests:        8,
		AuthDroppedRequests:        9,
		AuthUnknownTypes:           10,
		AccountingRequests:         11,
		AccountingResponses:        12,
		AcctDuplicateRequests:      13,
		AcctMalformedRequests:      14,
		AcctInvalidRequests:        15,
		AcctDroppedRequests:        16,
		AcctUnknownTypes:           17,
		ProxyAccessRequests:        18,
		ProxyAccessAccepts:         19,
		ProxyAccessRejects:         20,
		ProxyAccessChallenges:      21,
		ProxyAuthResponses:         22,
		ProxyAuthDuplicateRequests: 23,
		ProxyAuthMalformedRequests: 24,
		ProxyAuthInvalidRequests:   25,
		ProxyAuthDroppedRequests:   26,
		ProxyAuthUnknownTypes:      27,
		ProxyAccountingRequests:    28,
		ProxyAccountingResponses:   29,
		ProxyAcctDuplicateRequests: 30,
		ProxyAcctMalformedRequests: 31,
		ProxyAcctInvalidRequests:   32,
		ProxyAcctDroppedRequests:   33,
		ProxyAcctUnknownTypes:      34,
	}
}
