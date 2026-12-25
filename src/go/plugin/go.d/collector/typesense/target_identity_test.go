// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func TestCollector_TargetIdentity(t *testing.T) {
	ownershipunittest.AssertURLTarget(t, ownershipunittest.Endpoint{
		New:         func() ownershipunittest.Declare { return New().TargetIdentity },
		Config:      Config{},
		Key:         "url",
		Scheme:      "http",
		DefaultPort: 80,
		Default:     New().URL,
		Credentials: []string{
			"username",
			"password",
			"proxy_username",
			"proxy_password",
			"bearer_token_file",
			"api_key",
		},
		Unit: "target:go.d:typesense:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}
