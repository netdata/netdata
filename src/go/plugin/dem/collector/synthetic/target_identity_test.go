// SPDX-License-Identifier: GPL-3.0-or-later

package synthetic

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Lighthouse)(nil)

func TestLighthouse_TargetIdentity(t *testing.T) {
	ownershipunittest.AssertURLTarget(t, ownershipunittest.Endpoint{
		New:         func() ownershipunittest.Declare { return NewLighthouse(Dependencies{}).TargetIdentity },
		Config:      LighthouseConfig{},
		Key:         "url",
		Scheme:      "https",
		DefaultPort: 443,
		Default:     NewLighthouse(Dependencies{}).URL,
		Unit:        "target:dem:lighthouse:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}
