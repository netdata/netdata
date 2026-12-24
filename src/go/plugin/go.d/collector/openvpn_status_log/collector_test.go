// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureDir = "testdata/v2.5.1/"

const statusV2Header = "TITLE,OpenVPN\n" +
	"HEADER,CLIENT_LIST,Common Name,Real Address,Virtual Address,Virtual IPv6 Address," +
	"Bytes Received,Bytes Sent,Connected Since,Connected Since (time_t),Username,Client ID,Peer ID,Data Channel Cipher\n"

var allUsers = matcher.SimpleExpr{Includes: []string{"* *"}}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Artifacts(t *testing.T) {
	creator := collectorapi.DefaultRegistry["openvpn_status_log"]
	c := New()
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.LogPath = ""
	require.Error(t, c.Init(t.Context()))
	c.LogPath = "status.log"
	c.PerUserStats.Includes = []string{"~ ["}
	require.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	local := time.Date(2022, 7, 8, 15, 14, 42, 0, time.Local).Unix()
	tests := map[string]struct {
		clients, in, out float64
		users            map[string]float64
	}{
		"version1": {
			clients: 2,
			in:      6168,
			out:     6369,
			users: map[string]float64{
				`user_received_bytes_total{username="vpnclient"}`:     3084,
				`user_sent_bytes_total{username="vpnclient"}`:         3185,
				`user_connection_time_seconds{username="vpnclient"}`:  float64(now - local),
				`user_received_bytes_total{username="vpnclient2"}`:    3084,
				`user_sent_bytes_total{username="vpnclient2"}`:        3184,
				`user_connection_time_seconds{username="vpnclient2"}`: float64(now - local + 1),
			},
		},
		"version2": {
			clients: 2,
			in:      6241,
			out:     6369,
			users: map[string]float64{
				`user_received_bytes_total{username="vpnclient"}`:     3084,
				`user_sent_bytes_total{username="vpnclient"}`:         3185,
				`user_connection_time_seconds{username="vpnclient"}`:  float64(now - 1657281910),
				`user_received_bytes_total{username="vpnclient2"}`:    3157,
				`user_sent_bytes_total{username="vpnclient2"}`:        3184,
				`user_connection_time_seconds{username="vpnclient2"}`: float64(now - 1657281909),
			},
		},
		"version3": {
			clients: 2,
			in:      7308,
			out:     7235,
			users: map[string]float64{
				`user_received_bytes_total{username="vpnclient"}`:     3654,
				`user_sent_bytes_total{username="vpnclient"}`:         3618,
				`user_connection_time_seconds{username="vpnclient"}`:  float64(now - 1657281058),
				`user_received_bytes_total{username="vpnclient2"}`:    3654,
				`user_sent_bytes_total{username="vpnclient2"}`:        3617,
				`user_connection_time_seconds{username="vpnclient2"}`: float64(now - 1657281056),
			},
		},
		"version1-no-clients": {},
		"version2-no-clients": {},
		"version3-no-clients": {},
		"static-key":          {in: 19265, out: 261631},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Move the virtual clock past the fixture dates.
				time.Sleep(time.Until(time.Unix(now, 0)))
				path := fixtureDir + name + ".txt"
				for _, selector := range []matcher.SimpleExpr{{}, allUsers} {
					want := map[string]float64{
						"active_clients":  test.clients,
						"bytes_in_total":  test.in,
						"bytes_out_total": test.out,
					}
					c := newTestCollector(t, path, selector)
					require.NoError(t, c.Check(t.Context()))
					assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
					got, err := collecttest.CollectScalarSeries(c)
					require.NoError(t, err)
					if !selector.Empty() {
						maps.Copy(want, test.users)
					}
					assert.Equal(t, want, got)
					if !selector.Empty() && test.clients > 0 {
						collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
					}
				}
			})
		})
	}
}

func TestCollector_ClientListLayouts(t *testing.T) {
	// OpenVPN 2.4.9 ends at Peer ID. Later versions append Data Channel Cipher.
	const header24 = "Common Name,Real Address,Virtual Address,Virtual IPv6 Address," +
		"Bytes Received,Bytes Sent,Connected Since,Connected Since (time_t),Username,Client ID,Peer ID"
	const row24 = "vpn,192.0.2.1:1234,10.8.0.1,,11,22,2022-07-08 12:05:09,1657281909,other,1,2"
	tests := map[string]struct {
		header string
		row    string
	}{
		"OpenVPN 2.3.18": {
			header: "Common Name,Real Address,Virtual Address,Bytes Received,Bytes Sent," +
				"Connected Since,Connected Since (time_t),Username",
			row: "vpn,192.0.2.1:1234,10.8.0.1,11,22,2022-07-08 12:05:09,1657281909,other",
		},
		"OpenVPN 2.4.9": {
			header: header24,
			row:    row24,
		},
		"extra columns": {
			header: "New Field," + header24 + ",Data Channel Cipher,Another Field",
			row:    "ignore," + row24 + ",AES-256-GCM,ignore",
		},
		"reordered columns": {
			header: "Username,Bytes Sent,Real Address,Virtual Address,Client ID,Connected Since (time_t)," +
				"Virtual IPv6 Address,Common Name,Peer ID,Data Channel Cipher,Connected Since,Bytes Received",
			row: "other,22,192.0.2.1:1234,10.8.0.1,1,1657281909,,vpn,2,AES-256-GCM,2022-07-08 12:05:09,11",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(time.Unix(1657281969, 0)))
				path := filepath.Join(t.TempDir(), "status.log")
				c := newTestCollector(t, path, allUsers)
				input := "TITLE,OpenVPN\nHEADER,CLIENT_LIST," + test.header + "\nCLIENT_LIST," + test.row + "\n" +
					"HEADER,ROUTING_TABLE,Virtual Address,Common Name\nEND\n"
				for _, sep := range []string{",", "\t"} {
					writeStatus(t, path, strings.ReplaceAll(input, ",", sep))
					require.NoError(t, c.Check(t.Context()))
					got, err := collecttest.CollectScalarSeries(c)
					require.NoError(t, err)
					assert.Equal(t, map[string]float64{
						"active_clients":  1,
						"bytes_in_total":  11,
						"bytes_out_total": 22,
						`user_received_bytes_total{username="vpn"}`:    11,
						`user_sent_bytes_total{username="vpn"}`:        22,
						`user_connection_time_seconds{username="vpn"}`: 60,
					}, got, "separator %q", sep)
				}
			})
		})
	}
}

func TestCollector_ClientListHeaderChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.log")
	c := newTestCollector(t, path, allUsers)
	writeStatus(t, path, statusV2Header+"CLIENT_LIST,vpn,,,,11,12,,123,ignored,0,1,none\n")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Contains(t, got, `user_connection_time_seconds{username="vpn"}`)

	writeStatus(t, path, "TITLE,OpenVPN\nHEADER,CLIENT_LIST,Bytes Sent,Common Name,Bytes Received\nCLIENT_LIST,22,vpn,21\n")
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"active_clients":  1,
		"bytes_in_total":  21,
		"bytes_out_total": 22,
		`user_received_bytes_total{username="vpn"}`: 21,
		`user_sent_bytes_total{username="vpn"}`:     22,
	}, got)
}

func TestCollector_InvalidClientList(t *testing.T) {
	const title = "TITLE,OpenVPN\n"
	const header = "HEADER,CLIENT_LIST,Common Name,Bytes Received,Bytes Sent\n"
	for name, body := range map[string]string{
		"no client header":           "HEADER,ROUTING_TABLE,Common Name,Bytes Received,Bytes Sent\n",
		"row before header":          "CLIENT_LIST,vpn,1,2\n" + header,
		"missing column":             "HEADER,CLIENT_LIST,Common Name,Bytes Sent\n",
		"duplicate column":           "HEADER,CLIENT_LIST,Common Name,Bytes Sent,Bytes Received,Bytes Sent\n",
		"short row after valid row":  header + "CLIENT_LIST,vpn,1,2\nCLIENT_LIST,other,3\n",
		"extra value without column": header + "CLIENT_LIST,vpn,1,2,3\n",
		"empty final counter":        header + "CLIENT_LIST,vpn,1,2\nCLIENT_LIST,other,3,",
		"invalid received bytes":     header + "CLIENT_LIST,vpn,SYNTHETIC_SOURCE_MARKER,2\n",
		"negative sent bytes":        header + "CLIENT_LIST,vpn,1,-2\n",
		"overflowing received bytes": header + "CLIENT_LIST,vpn,9223372036854775808,2\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.log")
			writeStatus(t, path, title+body)
			c := newTestCollector(t, path, allUsers)
			err := c.Check(t.Context())
			assert.Error(t, err)
			collecttest.AssertErrorOmits(t, err, "SYNTHETIC_SOURCE_MARKER")
			_, err = collecttest.CollectScalarSeries(c)
			assert.Error(t, err)
			collecttest.AssertErrorOmits(t, err, "SYNTHETIC_SOURCE_MARKER")
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CommonNameSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.log")
	writeStatus(t, path, statusV2Header+
		"CLIENT_LIST,vpn.one,,,,11,12,,123,ignored,0,1,none\n"+
		"CLIENT_LIST,vpn.skip,,,,21,22,,123,vpn.one,0,2,none\n"+
		"CLIENT_LIST,other,,,,31,32,,123,vpn.one,0,3,none\n"+
		"CLIENT_LIST,UNDEF,,,,41,42,,123,vpn.one,0,4,none\n"+
		"CLIENT_LIST,,,,,51,52,,123,vpn.one,0,5,none\n"+
		"CLIENT_LIST,vpn.one,,,,61,62,,bad,ignored,0,6,none\n")
	c := newTestCollector(t, path, matcher.SimpleExpr{
		Includes: []string{"* vpn.*"},
		Excludes: []string{"* vpn.skip"},
	})
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"active_clients":  4,
		"bytes_in_total":  216,
		"bytes_out_total": 222,
		`user_received_bytes_total{username="vpn:2Eone"}`: 61,
		`user_sent_bytes_total{username="vpn:2Eone"}`:     62,
	}, got)
}

func TestCollector_ConnectionTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "status.log")
		c := newTestCollector(t, path, allUsers)
		now := time.Now()
		legacy := now.Add(-time.Minute).In(time.Local).Format("Mon Jan 2 15:04:05 2006")
		future := now.Add(time.Hour).In(time.Local).Format(time.DateTime)
		for _, stamp := range []string{legacy, "bad", future, legacy} {
			writeStatus(t, path, "OpenVPN CLIENT LIST\nCommon Name\nvpn,,5,6,"+stamp+"\nROUTING TABLE\n")
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, 5.0, got[`user_received_bytes_total{username="vpn"}`])
			assert.Equal(t, 6.0, got[`user_sent_bytes_total{username="vpn"}`])
			const key = `user_connection_time_seconds{username="vpn"}`
			if stamp == legacy {
				assert.Equal(t, 60.0, got[key])
			} else {
				assert.NotContains(t, got, key)
			}
		}
	})
}

func TestCollector_InvalidStatus(t *testing.T) {
	for name, path := range map[string]string{"empty": "testdata/empty.txt", "missing": filepath.Join(t.TempDir(), "missing"), "unknown header": "testdata/config.yaml"} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, path, allUsers)
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			collecttest.AssertErrorOmits(t, err, path)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, fixtureDir+"version1.txt", allUsers)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_UserChartLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.log")
	c := newTestCollector(t, path, allUsers)
	engine := collecttest.NewChartEngine(t, c)
	const row = "CLIENT_LIST,vpn,,,,11,12,,123,ignored,0,1,none\n"
	created := func(plan chartengine.Plan) []string {
		var ids []string
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["username"] == "vpn" {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}
	writeStatus(t, path, statusV2Header+row)
	require.NoError(t, c.Check(t.Context()))
	writeStatus(t, path, statusV2Header)
	assert.Empty(t, created(collecttest.CollectPlan(t, c, engine)))
	writeStatus(t, path, statusV2Header+row)
	initial := created(collecttest.CollectPlan(t, c, engine))
	require.NotEmpty(t, initial)

	// An oversized line after a valid record must abort the whole cycle.
	writeStatus(t, path, statusV2Header+row+strings.Repeat("x", bufio.MaxScanTokenSize+1))
	require.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.EqualValues(t, 2, meta.LastSuccessSeq)

	writeStatus(t, path, statusV2Header)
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
	writeStatus(t, path, statusV2Header+row)
	assert.ElementsMatch(t, initial, created(collecttest.CollectPlan(t, c, engine)))
}

func TestCollector_UsernameLabels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.log")
	var input strings.Builder
	input.WriteString(statusV2Header)
	names := []string{
		"team.a",
		"team_a",
		"team:2Ea",
		"team'one",
		"teamone",
		"_",
		"__",
		"user_traffic",
		"vpn_user_connection_time",
		"UNDEF",
		"",
	}
	for _, name := range names {
		fmt.Fprintf(&input, "CLIENT_LIST,%s,,,,11,12,,123,ignored,0,1,none\n", name)
	}
	writeStatus(t, path, input.String())
	c := newTestCollector(t, path, allUsers)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	labels := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["username"] != "" {
			name := a.Labels["username"]
			labels[name] = append(labels[name], a.Meta.Context)
			// Reusing a legacy ID would attach samples to another common name's history.
			assert.False(t, strings.HasSuffix(a.ChartID, "_user_traffic"), a.ChartID)
			assert.False(t, strings.HasSuffix(a.ChartID, "_user_connection_time"), a.ChartID)
		}
	}
	want := []string{
		"team:2Ea",
		"team_a",
		"team:3A2Ea",
		"team:27one",
		"teamone",
		":5F",
		":5F:5F",
		"user:5Ftraffic",
		"vpn_user_connection:5Ftime",
		"UNDEF",
		":empty",
	}
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	var contexts []string
	for _, metric := range module.Metrics {
		if metric.Scope == "user" {
			contexts = append(contexts, metric.Name)
		}
	}
	require.NotEmpty(t, contexts)
	require.Len(t, labels, len(want))
	for _, label := range want {
		assert.ElementsMatch(t, contexts, labels[label], label)
	}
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

func newTestCollector(t *testing.T, path string, selector matcher.SimpleExpr) *Collector {
	t.Helper()
	c := New()
	c.LogPath = path
	c.PerUserStats = selector
	require.NoError(t, c.Init(t.Context()))
	return c
}

func writeStatus(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
}
