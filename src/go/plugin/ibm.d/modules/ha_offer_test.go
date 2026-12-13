// SPDX-License-Identifier: GPL-3.0-or-later

// Package modules_test checks rules over every ibm.d module, registered as the plugin registers them.
package modules_test

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"

	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/as400"
	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/db2"
	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/mq"
	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/websphere/jmx"
	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/websphere/mp"
	_ "github.com/netdata/netdata/go/plugins/plugin/ibm.d/modules/websphere/pmi"
)

func TestTargetIdentifiersOfferHA(t *testing.T) {
	ownershipunittest.AssertTargetIdentifiersOfferHA(t, collectorapi.DefaultRegistry)
}
