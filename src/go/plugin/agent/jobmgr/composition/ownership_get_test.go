// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"encoding/json"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getJob reads the job's configuration through DynCfg get.
func (h *gateHarness) getJob() map[string]any {
	h.t.Helper()
	code, body := h.reply([]string{gateExternal, "get"}, "")
	require.Equal(h.t, 200, code, body)
	var got map[string]any
	require.NoError(h.t, json.Unmarshal([]byte(body), &got), body)
	return got
}

// The ha option is framework configuration that no collector's own
// configuration carries: get returns the job's own option, or the module
// default it inherited, so that a form that saves what get returned keeps the
// job shared.
func TestOwnershipGetKeepsHA(t *testing.T) {
	t.Run("dyncfg job", func(t *testing.T) {
		h := newGateHarness(t)
		h.addShared(`,"option_str":"value"`)
		h.standby()

		got := h.getJob()
		assert.Equal(t, map[string]any{"name": gateUnitName}, got["ha"])
		assert.Equal(t, "value", got["option_str"], "the collector's own configuration is unchanged")

		// Saving what get returned keeps the unit.
		body, err := json.Marshal(got)
		require.NoError(t, err)
		require.Equal(t, 202, h.command([]string{gateExternal, "update"}, string(body)))
		h.standby()
		unit, registered := h.consumer.registered(gateJobID)
		require.True(t, registered, "the job is still shared after the update")
		assert.Equal(t, gateUnitID, unit.ID)
	})
	t.Run("file job", func(t *testing.T) {
		config := sharedFileJob()
		config["ha"] = map[any]any{"enabled": true, "name": gateUnitName}
		h := newGateHarness(t, config)
		h.standby()

		assert.Equal(t, map[string]any{"enabled": true, "name": gateUnitName}, h.getJob()["ha"])
	})
	t.Run("file job inheriting the module default", func(t *testing.T) {
		config := sharedFileJob()
		delete(config, "ha")
		config.ApplyDefaults(confgroup.Default{HA: map[any]any{"name": gateUnitName}})
		h := newGateHarness(t, config)
		h.standby()

		assert.Equal(t, map[string]any{"name": gateUnitName}, h.getJob()["ha"])
	})
	t.Run("unshared job", func(t *testing.T) {
		h := newGateHarness(t)
		require.Equal(t, 202, h.command([]string{"go.d:collector:test", "add", "job"}, `{"update_every":1}`))
		require.Equal(t, 202, h.command([]string{gateExternal, "enable"}, ""))
		h.waitGraph(dyncfg.StatusRunning)

		assert.NotContains(t, h.getJob(), "ha")
	})
}
