// SPDX-License-Identifier: GPL-3.0-or-later

package plctag

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestValidate(t *testing.T) {
	zone := func(id string) map[string]string { return map[string]string{"zone": id} }
	for name, test := range map[string]struct {
		tags    []Config
		wantErr string
	}{
		"one tag":                      {tags: []Config{{Name: "speed"}}},
		"same name, different labels":  {tags: []Config{{Name: "temp", Labels: zone("1")}, {Name: "temp", Labels: zone("2")}}},
		"no tags":                      {wantErr: "no tags"},
		"uppercase name":               {tags: []Config{{Name: "Speed"}}, wantErr: "'name' must start with"},
		"unknown kind":                 {tags: []Config{{Name: "speed", Kind: "rate"}}, wantErr: "'kind' must be"},
		"negative counter":             {tags: []Config{{Name: "parts", Kind: KindCounter, Scale: -1}}, wantErr: "negative 'scale'"},
		"invalid label":                {tags: []Config{{Name: "temp", Labels: map[string]string{"a b": "1"}}}, wantErr: "invalid label name"},
		"blank label":                  {tags: []Config{{Name: "temp", Labels: zone(" ")}}, wantErr: "has no value"},
		"duplicate":                    {tags: []Config{{Name: "temp", Labels: zone("1")}, {Name: "temp", Labels: zone("1")}}, wantErr: "same name and labels"},
		"same name, different unit":    {tags: []Config{{Name: "temp", Unit: "C", Labels: zone("1")}, {Name: "temp", Unit: "F", Labels: zone("2")}}, wantErr: "same unit"},
		"same name, different labels ": {tags: []Config{{Name: "temp", Labels: zone("1")}, {Name: "temp"}}, wantErr: "label names"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Validate(test.tags)
			if test.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, test.wantErr)
			}
		})
	}
}

type testCollector struct {
	store metrix.CollectorStore
	set   *Set
	tpl   *chartengine.TemplateSet
	poll  Poll
}

func (c *testCollector) MetricStore() metrix.CollectorStore         { return c.store }
func (c *testCollector) ChartTemplateSet() *chartengine.TemplateSet { return c.tpl }
func (c *testCollector) Collect(context.Context) error              { c.set.Write(c.poll); return nil }

func newTestCollector(t *testing.T, tags []Config) *testCollector {
	t.Helper()
	require.NoError(t, Validate(tags))
	store := metrix.NewCollectorStore()
	tpl, err := NewTemplateSet("modbus", tags)
	require.NoError(t, err)
	return &testCollector{
		store: store,
		set:   NewSet(store, tags),
		tpl:   tpl,
	}
}

func TestSet_Write(t *testing.T) {
	c := newTestCollector(t, []Config{
		{Name: "temp", Unit: "Celsius", Scale: 0.1, Offset: -40, Labels: map[string]string{"zone": "1"}},
		{Name: "temp", Unit: "Celsius", Scale: 0.1, Offset: -40, Labels: map[string]string{"zone": "2"}},
		{Name: "parts", Unit: "parts/s", Kind: KindCounter},
		{Name: "pressure", Unit: "bar"},
	})

	c.poll = Poll{
		Values:   map[int]float64{0: 650, 1: 0, 2: 70000, 3: math.NaN()},
		Online:   true,
		Duration: 1500 * time.Microsecond,
		Requests: 2,
	}
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`device_status{device_status="online"}`:  1,
		`device_status{device_status="offline"}`: 0,
		`tag_temp{zone="1"}`:                     25,
		`tag_temp{zone="2"}`:                     -40,
		`tag_parts`:                              70000,
		`tags_read`:                              3,
		`tags_failed`:                            1,
		`poll_duration`:                          1.5,
		`poll_requests`:                          2,
	}, readFlat(c.store))
	assert.NotEmpty(t, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{
		RequiredContexts: map[string][]string{
			"modbus.device_status": {"online", "offline"},
			"modbus.tags":          {"read", "failed"},
			"modbus.tag.temp":      {"value"},
			"modbus.tag.parts":     {"value"},
		},
		ExcludeContextPatterns: []string{"modbus.tag.pressure"},
	})

	c.poll = Poll{}
	_, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`device_status{device_status="online"}`:  0,
		`device_status{device_status="offline"}`: 1,
	}, readFlat(c.store))
}

func readFlat(store metrix.CollectorStore) map[string]float64 {
	out := make(map[string]float64)
	store.Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, v metrix.SampleValue) {
		key := name
		sep := "{"
		labels.Range(func(k, val string) bool {
			key += sep + k + `="` + val + `"`
			sep = ","
			return true
		})
		if sep == "," {
			key += "}"
		}
		out[key] = v
	})
	return out
}
