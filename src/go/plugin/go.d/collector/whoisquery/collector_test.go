// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	whoisparser "github.com/likexian/whois-parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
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
		config  Config
		wantErr bool
	}{
		"domain and timeout": {
			config: Config{
				Source:  testDomain,
				Timeout: confopt.Duration(time.Second),
			},
		},
		"no domain": {
			config: Config{
				Timeout: confopt.Duration(time.Second),
			},
			wantErr: true,
		},
		"no timeout": {
			config: Config{
				Source: testDomain,
			},
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config

			err := c.Init(t.Context())

			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		reply   string
		wantErr string
	}{
		"domain has an expiration date": {
			reply: recordWithDate("2030-03-04T10:20:30Z"),
		},
		"domain is not registered": {
			reply:   "No match for EXAMPLE.TEST\n",
			wantErr: whoisparser.ErrNotFoundDomain.Error() + " (source: example.test)",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &fakeWhoisNetwork{
				replies: map[string]string{
					registryServer + " example.test": test.reply,
				},
			})

			err := c.Check(t.Context())

			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	// The clock of every test starts at 2000-01-01T00:00:00Z.
	tests := map[string]struct {
		expirationDate string
		want           float64
	}{
		"registered":                     {expirationDate: "2000-01-31T00:00:00Z", want: 30 * 24 * 60 * 60},
		"expires now":                    {expirationDate: "2000-01-01T00:00:00Z", want: 0},
		"expired":                        {expirationDate: "1999-12-31T00:00:00Z", want: -24 * 60 * 60},
		"part of a second before expiry": {expirationDate: "2000-01-01T00:00:10.9Z", want: 10},
		"part of a second after expiry":  {expirationDate: "1999-12-31T23:59:49.1Z", want: -10},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newTestCollector(t, &fakeWhoisNetwork{
					replies: map[string]string{
						registryServer + " example.test": recordWithDate(test.expirationDate),
					},
				})

				got, err := collecttest.CollectScalarSeries(c)

				require.NoError(t, err)
				assert.Equal(t, map[string]float64{
					`expiry{domain="example.test"}`:                         test.want,
					`days_until_expiration_warning{domain="example.test"}`:  45,
					`days_until_expiration_critical{domain="example.test"}`: 7,
				}, got)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			})
		})
	}
}

func TestCollector_CollectRecoversAfterFailedLookup(t *testing.T) {
	network := &fakeWhoisNetwork{
		replies: map[string]string{
			registryServer + " example.test": "Number of allowed queries exceeded.\n",
		},
	}
	c := newTestCollector(t, network)

	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, whoisparser.ErrDomainLimitExceed)

	network.replies[registryServer+" example.test"] = recordWithDate("2030-03-04T10:20:30Z")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Contains(t, got, `expiry{domain="example.test"}`)
}

func newTestCollector(t *testing.T, network *fakeWhoisNetwork) *Collector {
	t.Helper()
	c := New()
	c.Source = testDomain
	c.DaysUntilWarn = 45
	c.DaysUntilCrit = 7
	require.NoError(t, c.Init(t.Context()))
	c.whois.client.SetDialer(network)
	return c
}
