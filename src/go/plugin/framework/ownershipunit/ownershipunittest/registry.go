// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunittest

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// AssertTargetIdentifiersOfferHA fails for every module of the registry whose
// collector declares a target identity (collectorapi.TargetIdentifier) and
// whose job form has no "ha" property: a collector that can tell its target
// apart is meant to be shared, so its form must offer the option. Each plugin
// calls it with the registry it runs.
func AssertTargetIdentifiersOfferHA(t *testing.T, registry collectorapi.Registry) {
	t.Helper()
	identifiers := 0
	for _, module := range slices.Sorted(maps.Keys(registry)) {
		creator := registry[module]
		var collector any
		switch {
		case creator.CreateV2 != nil:
			collector = creator.CreateV2()
		case creator.Create != nil:
			collector = creator.Create()
		default:
			continue
		}
		if _, ok := collector.(collectorapi.TargetIdentifier); !ok {
			continue
		}
		identifiers++
		var form struct {
			JSONSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"jsonSchema"`
		}
		require.NoErrorf(t, json.Unmarshal([]byte(creator.JobConfigSchema), &form), "%s: job form", module)
		_, offered := form.JSONSchema.Properties[ownershipunit.OptionKey]
		assert.Truef(t, offered, "%s declares a target identity, but its job form does not offer %q",
			module, ownershipunit.OptionKey)
	}
	require.NotZero(t, identifiers, "no module of the registry declares a target identity; the rule checks nothing")
}
