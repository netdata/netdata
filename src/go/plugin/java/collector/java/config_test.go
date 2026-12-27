// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestJavaJobDefaultsAndChecks(t *testing.T) {
	runtime, _ := runtimeFixture(t)
	creator := Creator(runtime)
	stock, err := os.ReadFile("../../config/java/java.conf")
	require.NoError(t, err)
	require.NoError(t, creator.InputValidator.ValidateFile(stock))
	var file struct {
		Jobs []Config `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(stock, &file))
	off := Config{
		Include: "*",
	}
	require.Equal(t, []Config{off}, file.Jobs)
	require.Equal(t, &off, creator.Config())
	c := creator.CreateV2().(*Collector)
	require.Equal(t, off, c.Configuration())
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config)
	const live = `{"live_instrumentation":true,"include":"!orders-test*.jar orders*.jar"}`
	require.NoError(t, creator.InputValidator.ValidateJob([]byte(live), "application/json"))
	require.NoError(t, json.Unmarshal([]byte(live), &c.Config))
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	require.NoDirExists(t, runtime.StateDir)
	c.Include = "!orders.jar"
	require.Error(t, c.Init(t.Context()))
	require.Error(t, c.Check(t.Context()))
}

func TestIncludeSelectsApplications(t *testing.T) {
	for name, test := range map[string]struct {
		include  string
		selected []string
		skipped  []string
	}{
		"everything":       {include: "*", selected: []string{"orders.jar", protocol.UnnamedApplication}},
		"exact name":       {include: "orders.jar", selected: []string{"orders.jar"}, skipped: []string{"orders-2.jar", "Orders.jar"}},
		"several patterns": {include: " orders*.jar\tbilling*.jar ", selected: []string{"orders-2.jar", "billing.jar"}, skipped: []string{"stock.jar"}},
		"all but one":      {include: "!billing*.jar *", selected: []string{"orders.jar"}, skipped: []string{"billing-1.2.jar"}},
		"first match wins": {include: "* !billing*.jar", selected: []string{"billing-1.2.jar"}},
	} {
		t.Run(name, func(t *testing.T) {
			runtime, _ := runtimeFixture(t)
			c := New(runtime)
			c.Include = test.include
			require.NoError(t, c.Init(t.Context()))
			for _, application := range append(test.selected, test.skipped...) {
				p := protocol.Process{Application: application}
				assert.False(t, c.selects(p), "%s without the opt-in", application)
			}

			c.LiveInstrumentation = true
			for _, application := range test.selected {
				assert.True(t, c.selects(protocol.Process{Application: application}), application)
			}
			for _, application := range test.skipped {
				assert.False(t, c.selects(protocol.Process{Application: application}), application)
			}
		})
	}
}
