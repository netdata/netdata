// SPDX-License-Identifier: GPL-3.0-or-later

package redis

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
		Key:         "address",
		Scheme:      "redis",
		DefaultPort: 6379,
		Default:     New().Address,
		Credentials: []string{"username", "password"},
		Unit:        "target:go.d:redis:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}
