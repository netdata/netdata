// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataPikaInfoAll, _   = os.ReadFile("testdata/pika/info_all.txt")
	dataVer609InfoAll, _ = os.ReadFile("testdata/v6.0.9/info_all.txt")

	dataGarnetInfoAll, _             = os.ReadFile("testdata/garnet/info_all.txt")
	dataGarnetInfoKeyspace, _        = os.ReadFile("testdata/garnet/info_keyspace.txt")
	dataGarnetInfoCommandstats, _    = os.ReadFile("testdata/garnet/info_commandstats.txt")
	dataGarnetInfoCommandstatsOff, _ = os.ReadFile("testdata/garnet/info_commandstats_disabled.txt")

	dataValkeyInfoAll, _    = os.ReadFile("testdata/valkey/info_all.txt")
	dataDragonflyInfoAll, _ = os.ReadFile("testdata/dragonfly/info_all.txt")
	dataKeydbInfoAll, _     = os.ReadFile("testdata/keydb/info_all.txt")
	dataKvrocksInfoAll, _   = os.ReadFile("testdata/kvrocks/info_all.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":                dataConfigJSON,
		"dataConfigYAML":                dataConfigYAML,
		"dataPikaInfoAll":               dataPikaInfoAll,
		"dataVer609InfoAll":             dataVer609InfoAll,
		"dataGarnetInfoAll":             dataGarnetInfoAll,
		"dataGarnetInfoKeyspace":        dataGarnetInfoKeyspace,
		"dataGarnetInfoCommandstats":    dataGarnetInfoCommandstats,
		"dataGarnetInfoCommandstatsOff": dataGarnetInfoCommandstatsOff,
		"dataValkeyInfoAll":             dataValkeyInfoAll,
		"dataDragonflyInfoAll":          dataDragonflyInfoAll,
		"dataKeydbInfoAll":              dataKeydbInfoAll,
		"dataKvrocksInfoAll":            dataKvrocksInfoAll,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_ConfigSchemaMatchesMetadata(t *testing.T) {
	// Defaults are not compared: the form pre-fills autodetection_retry with 60 so UI-created jobs retry a failed
	// start, while file-based jobs default to 0 as documented.
	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			config: New().Config,
		},
		"fails on unset 'address'": {
			wantFail: true,
			config: Config{
				Address: "",
			},
		},
		"fails on invalid 'address' format": {
			wantFail: true,
			config: Config{
				Address: "127.0.0.1:6379",
			},
		},
		"fails on invalid TLSCA": {
			wantFail: true,
			config: Config{
				Address: "redis://127.0.0.1:6379",
				TLSConfig: tlscfg.TLSConfig{
					TLSCA: "testdata/tls",
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config
			defer collr.Cleanup(context.Background())

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		prepare  func(t *testing.T) *Collector
		wantFail bool
	}{
		"success on valid response v6.0.9": {
			prepare: prepareInfo(dataVer609InfoAll),
		},
		"success on valid response garnet": {
			prepare: prepareGarnet(dataGarnetInfoCommandstats),
		},
		"success on garnet with commandstats disabled": {
			prepare: prepareGarnet(dataGarnetInfoCommandstatsOff),
		},
		"success on valid response valkey 9.1.2": {
			prepare: prepareInfo(dataValkeyInfoAll),
		},
		"success on valid response dragonfly df-v2.0.0": {
			prepare: prepareInfo(dataDragonflyInfoAll),
		},
		"success on valid response keydb 6.3.4": {
			prepare: prepareInfo(dataKeydbInfoAll),
		},
		"success on valid response kvrocks 2.17.0": {
			prepare: prepareInfo(dataKvrocksInfoAll),
		},
		"fails on error on Info": {
			wantFail: true,
			prepare:  prepareInfoError,
		},
		"fails on response from not Redis instance": {
			wantFail: true,
			prepare:  prepareInfo(dataPikaInfoAll),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := test.prepare(t)

			if test.wantFail {
				assert.Error(t, collr.Check(context.Background()))
			} else {
				assert.NoError(t, collr.Check(context.Background()))
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	collr := New()
	assert.NotPanics(t, func() { collr.Cleanup(context.Background()) })

	m := &mockRedisClient{}
	collr = newTestCollector(t, m)

	collr.Cleanup(context.Background())

	assert.True(t, m.calledClose)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		prepare       func(t *testing.T) *Collector
		wantCollected map[string]float64
	}{
		"success on valid response v6.0.9": {
			prepare:       prepareInfo(dataVer609InfoAll),
			wantCollected: readInfoMetrics(t, "v6.0.9"),
		},
		"success on valid response garnet (commandstats enabled)": {
			prepare:       prepareGarnet(dataGarnetInfoCommandstats),
			wantCollected: garnetWantCollected(t, true),
		},
		"success on valid response garnet (commandstats disabled)": {
			prepare:       prepareGarnet(dataGarnetInfoCommandstatsOff),
			wantCollected: garnetWantCollected(t, false),
		},
		"success on valid response valkey 9.1.2": {
			prepare:       prepareInfo(dataValkeyInfoAll),
			wantCollected: readInfoMetrics(t, "valkey"),
		},
		"success on valid response dragonfly df-v2.0.0": {
			prepare:       prepareInfo(dataDragonflyInfoAll),
			wantCollected: readInfoMetrics(t, "dragonfly"),
		},
		"success on valid response keydb 6.3.4": {
			prepare:       prepareInfo(dataKeydbInfoAll),
			wantCollected: readInfoMetrics(t, "keydb"),
		},
		"success on valid response kvrocks 2.17.0": {
			prepare:       prepareInfo(dataKvrocksInfoAll),
			wantCollected: readInfoMetrics(t, "kvrocks"),
		},
		"fails on error on Info": {
			prepare: prepareInfoError,
		},
		"fails on response from not Redis instance": {
			prepare: prepareInfo(dataPikaInfoAll),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := test.prepare(t)

			mx, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
			if test.wantCollected == nil {
				require.Error(t, err)
				assert.Empty(t, mx)
				return
			}
			require.NoError(t, err)
			copyTimeRelatedMetrics(mx, test.wantCollected)
			assert.Equal(t, test.wantCollected, mx)
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
		})
	}
}

// readInfoMetrics loads independently specified expectations kept beside each INFO fixture.
func readInfoMetrics(t *testing.T, server string) map[string]float64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", server, "metrics.json"))
	require.NoError(t, err)
	var want map[string]float64
	require.NoError(t, json.Unmarshal(data, &want))
	require.NotEmpty(t, want)
	return want
}

// Garnet commandstats provides measured call counts and placeholder timings.
var garnetCommandstatsMetrics = map[string]float64{
	`command_calls{command="CLIENT|SETINFO"}`: 2,
	`command_calls{command="DBSIZE"}`:         1,
	`command_calls{command="GET"}`:            1,
	`command_calls{command="HELLO"}`:          1,
	`command_calls{command="HSET"}`:           1,
	`command_calls{command="INFO"}`:           4,
	`command_calls{command="LPUSH"}`:          1,
	`command_calls{command="PING"}`:           1,
	`command_calls{command="SET"}`:            3,
}

func garnetWantCollected(t *testing.T, withCommandstats bool) map[string]float64 {
	t.Helper()
	want := readInfoMetrics(t, "garnet")
	if withCommandstats {
		maps.Copy(want, garnetCommandstatsMetrics)
	}
	return want
}

func collectMetrics(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	mx, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	return mx
}

func copyTimeRelatedMetrics(dst, src map[string]float64) {
	for k, v := range src {
		switch {
		case k == "rdb_last_save_time",
			strings.HasPrefix(k, "ping_latency"):

			if _, ok := dst[k]; ok {
				dst[k] = v
			}
		}
	}
}

func prepareInfo(infoAll []byte) func(t *testing.T) *Collector {
	return func(t *testing.T) *Collector {
		return newTestCollector(t, &mockRedisClient{
			info: map[string][]byte{"all": infoAll},
		})
	}
}

func prepareGarnet(commandstats []byte) func(t *testing.T) *Collector {
	return func(t *testing.T) *Collector {
		return newTestCollector(t, newGarnetMock(commandstats))
	}
}

func prepareInfoError(t *testing.T) *Collector {
	return newTestCollector(t, &mockRedisClient{})
}

func newGarnetMock(commandstats []byte) *mockRedisClient {
	return &mockRedisClient{
		info: map[string][]byte{
			"all":          dataGarnetInfoAll,
			"keyspace":     dataGarnetInfoKeyspace,
			"commandstats": commandstats,
		},
	}
}

func newTestCollector(t *testing.T, rdb *mockRedisClient) *Collector {
	t.Helper()
	collr := New()
	require.NoError(t, collr.Init(context.Background()))
	// Replace the client Init created; it never connected.
	require.NoError(t, collr.closeClient())
	collr.setClient(rdb)
	t.Cleanup(func() { collr.Cleanup(context.Background()) })
	return collr
}

type mockRedisClient struct {
	info        map[string][]byte // INFO reply per section; requesting a missing section fails
	infoCalls   map[string]int
	calledClose bool
	pingCalls   int
	ping        func() error
}

func (m *mockRedisClient) Info(_ context.Context, sections ...string) *redis.StringCmd {
	section := "all"
	if len(sections) > 0 {
		section = sections[0]
	}
	if m.infoCalls == nil {
		m.infoCalls = make(map[string]int)
	}
	m.infoCalls[section]++

	reply, ok := m.info[section]
	if !ok {
		return redis.NewStringResult("", fmt.Errorf("error on INFO %s", section))
	}
	return redis.NewStringResult(string(reply), nil)
}

func (m *mockRedisClient) Ping(context.Context) *redis.StatusCmd {
	m.pingCalls++
	if m.ping != nil {
		return redis.NewStatusResult("PONG", m.ping())
	}
	return redis.NewStatusResult("PONG", nil)
}

func (m *mockRedisClient) SlowLogGet(ctx context.Context, num int64) *redis.SlowLogCmd {
	cmd := redis.NewSlowLogCmd(ctx, "slowlog", "get", num)
	cmd.SetVal([]redis.SlowLog{})
	return cmd
}

func (m *mockRedisClient) Close() error {
	m.calledClose = true
	return nil
}
