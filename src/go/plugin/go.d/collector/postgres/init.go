// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

func (c *Collector) initDBSelector() (matcher.Matcher, error) {
	if c.DBSelector == "" {
		return nil, nil
	}

	return matcher.NewSimplePatternsMatcher(c.DBSelector)
}

// initCloudAuth validates the cloud authentication settings and, when they are enabled, creates the token provider
// that every connection authenticates with.
func (c *Collector) initCloudAuth() error {
	if err := c.CloudAuth.Validate(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}
	if !c.CloudAuth.IsEnabled() {
		return nil
	}
	cred, err := c.CloudAuth.NewCredential()
	if err != nil {
		return fmt.Errorf("config validation: creating cloud auth credential: %v", err)
	}
	provider, err := cloudauth.NewTokenProvider(
		cred,
		[]string{sqladapter.AzurePostgreSQLAADScope},
		cloudauth.DefaultTokenRefreshMargin,
	)
	if err != nil {
		return fmt.Errorf("config validation: creating cloud auth token provider: %v", err)
	}
	c.azureTokenProvider = provider
	return nil
}

// initPlanCapture returns the plan capture loop, or nil when plan history capture is off. Capture follows the charted
// statements, so max_statements: 0 turns it off too.
func (c *Collector) initPlanCapture(router *pgfunc.Router) *planCaptureLoop {
	q := c.Functions.QueryPlan
	if !q.History || q.Disabled || c.planHistory == nil || c.MaxStatements <= 0 {
		return nil
	}
	return &planCaptureLoop{plans: router.NewPlanCapture(), queue: make(chan []pgfunc.CaptureStatement, 1)}
}
