// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Artifacts(t *testing.T) {
	creator := collectorapi.DefaultRegistry["openvpn"]
	// The DynCfg form sets a retry interval even when file jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(t, creator, New().Config, "autodetection_retry")
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.PerUserStats.Includes = []string{"~ ["}
	require.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, fail := range map[string]string{
		"version only":       "",
		"connection failure": "connect",
		"version failure":    "version",
	} {
		t.Run(name, func(t *testing.T) {
			c, s := newTestCollector(t, allUsers)
			s.fail = fail
			err := c.Check(t.Context())
			if fail == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errManagement)
			}
			if fail == "connect" {
				assert.Equal(t, []string{"connect"}, s.calls)
			} else {
				assert.Equal(t, []string{"connect", "version", "disconnect"}, s.calls)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.False(t, s.connected)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := newTestCollector(t, matcher.SimpleExpr{
			Includes: []string{"* vpn.*"},
			Excludes: []string{"* vpn.skip"},
		})
		s.rows = []string{
			userRow("vpn.one", "ignored", 11, 12, 100),
			userRow("UNDEF", "vpn.two", 21, 22, 200),
			userRow("vpn.skip", "ignored", 31, 32, 300),
			userRow("other", "vpn.three", 41, 42, 400),
			userRow("vpn.one", "ignored", 51, 52, 500),
		}
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, []string{"connect", "load-stats", "status 3", "disconnect"}, s.calls)
		assert.Equal(t, map[string]float64{
			"active_clients":  1,
			"bytes_in_total":  7811,
			"bytes_out_total": 7667,
			`user_received_bytes_total{username="vpn:2Eone"}`:    51,
			`user_sent_bytes_total{username="vpn:2Eone"}`:        52,
			`user_connection_time_seconds{username="vpn:2Eone"}`: 500,
			`user_received_bytes_total{username="vpn:2Etwo"}`:    21,
			`user_sent_bytes_total{username="vpn:2Etwo"}`:        22,
			`user_connection_time_seconds{username="vpn:2Etwo"}`: 200,
		}, got)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	})
}

func TestCollector_CollectWithoutSelector(t *testing.T) {
	c, s := newTestCollector(t, matcher.SimpleExpr{})
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, []string{"connect", "load-stats", "disconnect"}, s.calls)
	assert.Equal(t, map[string]float64{
		"active_clients":  1,
		"bytes_in_total":  7811,
		"bytes_out_total": 7667,
	}, got)
}

func TestCollector_FailedCycleAndRecovery(t *testing.T) {
	for _, fail := range []string{"connect", "load-stats", "status 3"} {
		t.Run(fail, func(t *testing.T) {
			c, s := newTestCollector(t, allUsers)
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			s.load = "SUCCESS: nclients=0,bytesin=0,bytesout=0"
			s.fail = fail
			_, err = collecttest.CollectScalarSeries(c)
			require.ErrorIs(t, err, errManagement)
			assert.False(t, s.connected)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)
			s.fail = ""
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{"active_clients": 0, "bytes_in_total": 0, "bytes_out_total": 0}, got)
			assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledDuringPoll(t *testing.T) {
	c, s := newTestCollector(t, allUsers)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.afterLoad = cancel
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	cc.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cc.AbortCycle()
	assert.Equal(t, []string{"connect", "load-stats", "disconnect"}, s.calls)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_UserChartLifecycle(t *testing.T) {
	c, s := newTestCollector(t, allUsers)
	engine := collecttest.NewChartEngine(t, c)
	row := userRow("vpn", "ignored", 11, 12, 100)
	s.rows = []string{row}
	created := func(plan chartengine.Plan) []string {
		var ids []string
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["username"] == "vpn" {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}
	initial := created(collecttest.CollectPlan(t, c, engine))
	require.NotEmpty(t, initial)
	s.rows = nil
	s.fail = "status 3"
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, errManagement)
	s.fail = ""
	// Stay absent beyond both chart expiry and the store's series retention.
	for missing := 1; missing <= 12; missing++ {
		plan := collecttest.CollectPlan(t, c, engine)
		var removed []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				removed = append(removed, a.ChartID)
			case chartengine.UpdateChartAction:
				assert.NotContains(t, initial, a.ChartID)
			}
		}
		if missing == 5 {
			assert.ElementsMatch(t, initial, removed)
		} else {
			assert.Empty(t, removed)
		}
	}
	s.rows = []string{row}
	assert.ElementsMatch(t, initial, created(collecttest.CollectPlan(t, c, engine)))
}

func TestCollector_UsernameLabels(t *testing.T) {
	c, s := newTestCollector(t, allUsers)
	names := []string{"team.a", "team_a", "team:2Ea", "team'one", "teamone", "_", "__"}
	for i, name := range names {
		s.rows = append(s.rows, userRow(name, "ignored", i+1, 0, 10))
	}
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	contexts := documentedUserContexts(t)
	got := make(map[string][]string)
	for _, action := range plan.Actions {
		a, ok := action.(chartengine.CreateChartAction)
		if !ok || a.Labels["username"] == "" {
			continue
		}
		label := a.Labels["username"]
		got[label] = append(got[label], a.Meta.Context)
	}
	want := []string{"team:2Ea", "team_a", "team:3A2Ea", "team:27one", "teamone", ":5F", ":5F:5F"}
	require.Len(t, got, len(want))
	for _, label := range want {
		assert.ElementsMatch(t, contexts, got[label], label)
	}
}

func documentedUserContexts(t *testing.T) []string {
	t.Helper()
	var metadata struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Name    string
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &metadata))
	require.Len(t, metadata.Modules, 1)
	var contexts []string
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		if scope.Name == "user" {
			require.Equal(t, []struct{ Name string }{{Name: "username"}}, scope.Labels)
			for _, metric := range scope.Metrics {
				contexts = append(contexts, metric.Name)
			}
		}
	}
	require.NotEmpty(t, contexts)
	return contexts
}

// V1 ended every user chart ID with one of these suffixes. Reusing an ID
// for a different username would attach that user's samples to the old history.
func TestCollector_UserChartsAvoidLegacyIDs(t *testing.T) {
	c, s := newTestCollector(t, allUsers)
	for _, name := range []string{"user_traffic", "user_connection_time", "vpn_user_traffic", "vpn_user_connection_time"} {
		s.rows = append(s.rows, userRow(name, "ignored", 1, 2, 3))
	}
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	users := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["username"] != "" {
			users[a.Labels["username"]] = true
			assert.False(t, strings.HasSuffix(a.ChartID, "_user_traffic"), a.ChartID)
			assert.False(t, strings.HasSuffix(a.ChartID, "_user_connection_time"), a.ChartID)
		}
	}
	assert.Len(t, users, len(s.rows))
}

func TestUsernameLabel_AgentLimit(t *testing.T) {
	prefix := strings.Repeat("a", 799)
	assert.Equal(t, prefix, usernameLabel(prefix))
	for _, name := range []string{prefix, strings.Repeat(".", 267)} {
		a, b := usernameLabel(name+"1"), usernameLabel(name+"2")
		assert.LessOrEqual(t, len(a), 799)
		assert.NotEqual(t, a, b)
	}
}

var allUsers = matcher.SimpleExpr{Includes: []string{"* *"}}

func newTestCollector(t *testing.T, selector matcher.SimpleExpr) (*Collector, *managementSocket) {
	t.Helper()
	c := New()
	c.PerUserStats = selector
	require.NoError(t, c.Init(t.Context()))
	version, err := os.ReadFile("client/testdata/version.txt")
	require.NoError(t, err)
	load, err := os.ReadFile("client/testdata/load-stats.txt")
	require.NoError(t, err)
	s := &managementSocket{version: string(version), load: string(load)}
	c.client.Client = s
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, s
}

func userRow(username, cn string, received, sent, age int) string {
	const row = "CLIENT_LIST\t%s\t127.0.0.1:1234\t10.0.0.1\t%d\t%d\tThu May 9 05:01:44 2019\t%d\t%s"
	return fmt.Sprintf(row, cn, received, sent, time.Now().Unix()-int64(age), username)
}

// Exercise the management client's command selection and response parsing.
type managementSocket struct {
	version, load string
	rows          []string
	calls         []string
	fail          string
	connected     bool
	afterLoad     func()
}

var errManagement = errors.New("management interface unavailable")

func (s *managementSocket) Connect() error {
	s.calls = append(s.calls, "connect")
	if s.fail == "connect" {
		return errManagement
	}
	if s.connected {
		return errors.New("already connected")
	}
	s.connected = true
	return nil
}

func (s *managementSocket) Disconnect() error {
	s.calls = append(s.calls, "disconnect")
	s.connected = false
	return nil
}

func (s *managementSocket) Command(command string, process socket.Processor) error {
	if !s.connected {
		return errors.New("not connected")
	}
	cmd := strings.TrimSpace(command)
	s.calls = append(s.calls, cmd)
	if cmd == s.fail {
		return errManagement
	}
	var response string
	switch cmd {
	case "version":
		response = s.version
	case "load-stats":
		response = s.load
		if s.afterLoad != nil {
			s.afterLoad()
		}
	case "status 3":
		response = strings.Join(s.rows, "\n") + "\nEND"
	default:
		return fmt.Errorf("unexpected command %q", cmd)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(response), "\n") {
		more, err := process([]byte(line))
		if err != nil || !more {
			return err
		}
	}
	return nil
}
