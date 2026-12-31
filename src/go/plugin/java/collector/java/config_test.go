// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

func TestFormAndMetadata(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, Creator(nil), New(nil).Config)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)

	alerts, err := os.ReadFile("../../../../../health/health.d/java.conf")
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, chartTemplateYAML)
	// The check doesn't fit the others: one has a share as its unit, and one uses a dimension with a space.
	collecttest.AssertHealthAlertsMatchMetadataWith(t, alerts, metadata, collecttest.HealthAlertsCheck{
		ContextPrefix: "java.pool_",
	})
}

func TestConfigCheck(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr string
	}{
		"service": {
			config: Config{
				Name:        "orders@shop",
				UpdateEvery: 1,
				Application: "orders",
				Service:     "shop",
				Load:        "runtime",
			},
		},
		"account": {
			config: Config{
				Name:        "orders@~alice",
				Application: "orders",
				Account:     "alice",
			},
		},
		"characters that a name cannot have": {
			config: Config{
				Name:        "shop_orders@shop_x2dapi",
				Application: "shop.orders",
				Service:     `shop\x2dapi`,
			},
		},
		"no application": {
			config: Config{
				Name:    "orders@shop",
				Service: "shop",
			},
			wantErr: "application is required",
		},
		"no owner": {
			config: Config{
				Name:        "orders",
				Application: "orders",
			},
			wantErr: "service is required",
		},
		"two owners": {
			config: Config{
				Name:        "orders@shop",
				Application: "orders",
				Service:     "shop",
				Account:     "alice",
			},
			wantErr: "either service or account",
		},
		"file name as application": {
			config: Config{
				Name:        "orders-1_4_jar@shop",
				Application: "orders-1.4.jar",
				Service:     "shop",
			},
			wantErr: `application must be the JAR file name without ".jar" and version`,
		},
		"unit file as service": {
			config: Config{
				Name:        "orders@shop_service",
				Application: "orders",
				Service:     "shop.service",
			},
			wantErr: `service must be the name without ".service" and instance`,
		},
		"instance as service": {
			config: Config{
				Name:        "orders@shop_2",
				Application: "orders",
				Service:     "shop@2",
			},
			wantErr: `service must be the name without ".service" and instance`,
		},
		"number that is part of the application": {
			config: Config{
				Name:        "orders-1@shop",
				Application: "orders-1",
				Service:     "shop",
			},
		},
		"unknown load": {
			config: Config{
				Name:        "orders@shop",
				Application: "orders",
				Service:     "shop",
				Load:        "restart",
			},
			wantErr: `load must be "never", "startup" or "runtime", got "restart"`,
		},
		"interval": {
			config: Config{
				Name:        "orders@shop",
				UpdateEvery: 2,
				Application: "orders",
				Service:     "shop",
			},
			wantErr: "update_every must be 1",
		},
		"negative interval": {
			config: Config{
				Name:        "orders@shop",
				UpdateEvery: -1,
				Application: "orders",
				Service:     "shop",
			},
			wantErr: "update_every must be 1",
		},
		"another name": {
			config: Config{
				Name:        "java",
				Application: "orders",
				Service:     "shop",
			},
			wantErr: `must be "orders@shop", got "java"`,
		},
		"name of a service instead of an account": {
			config: Config{
				Name:        "orders@alice",
				Application: "orders",
				Account:     "alice",
			},
			wantErr: `must be "orders@~alice", got "orders@alice"`,
		},
		"no name": {
			config: Config{
				Application: "orders",
				Service:     "shop",
			},
			wantErr: `must be "orders@shop"`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New(nil)
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, c.Check(t.Context()))
			assert.Equal(t, jvm.Application{
				Name:    test.config.Application,
				Service: test.config.Service,
				Account: test.config.Account,
			}, c.target())
		})
	}
}
