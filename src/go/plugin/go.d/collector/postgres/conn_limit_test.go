// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

// The job timeout limits a connection attempt that has no deadline, including its Azure AD token request.
func TestCollector_ConnectionAttemptLimitCoversTokenRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, err := cloudauth.NewTokenProvider(fakeAADTokenCredential{
			getToken: func(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
				<-ctx.Done()
				return azcore.AccessToken{}, ctx.Err()
			},
		}, []string{"scope"}, time.Minute)
		require.NoError(t, err)
		c := New()
		c.Timeout = confopt.Duration(2 * time.Second)
		c.CloudAuth.Provider = cloudauth.ProviderAzureAD
		c.azureTokenProvider = provider
		db, err := c.newConnectionPool()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		start := time.Now()
		err = db.PingContext(context.Background())

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 2*time.Second, time.Since(start))
	})
}
