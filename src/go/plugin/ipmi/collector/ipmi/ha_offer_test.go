// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ipmi

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

func TestTargetIdentifiersOfferHA(t *testing.T) {
	ownershipunittest.AssertTargetIdentifiersOfferHA(t, collectorapi.DefaultRegistry)
}
