// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	provider, err := cloudauth.NewTokenProvider(fakeAADTokenCredential{
		getToken: func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
			return azcore.AccessToken{Token: "aad-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
		},
	}, []string{"scope"}, time.Minute)
	require.NoError(t, err)

	for name, dsn := range map[string]string{
		"DSN that does not parse":             "host=127.0.0.1 port=1 user=netdata password = sentinel sslmode=bad",
		"password read as a part of the host": "postgres://netdata:sentinel@sentinel@127.0.0.1:1/postgres",
	} {
		for authName, auth := range map[string]cloudauth.Config{
			"password":   {},
			"cloud auth": {Provider: cloudauth.ProviderAzureAD},
		} {
			t.Run(name+", "+authName, func(t *testing.T) {
				c := New()
				c.DSN = dsn
				c.CloudAuth = auth
				c.azureTokenProvider = provider

				_, err := c.openPrimaryConnection()

				require.ErrorContains(t, err, "percent-encode special characters")
				assert.NotContains(t, err.Error(), "sentinel")
			})
		}
	}
}
