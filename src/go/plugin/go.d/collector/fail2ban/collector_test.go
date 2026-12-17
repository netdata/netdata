// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataStatus, _     = os.ReadFile("testdata/fail2ban-status.txt")
	dataJailStatus, _ = os.ReadFile("testdata/fail2ban-jail-status.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
		"dataStatus":     dataStatus,
		"dataJailStatus": dataJailStatus,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	require.NoError(t, New().Init(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() {
		c.Cleanup(t.Context())
		c.Cleanup(t.Context())
	})
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(*fakeFail2ban)
		wantErr string
	}{
		"two jails": {
			setup: func(*fakeFail2ban) {},
		},
		"one of the listed jails stops": {
			setup: func(f *fakeFail2ban) {
				f.onStatus = func() { f.stop("sshd") }
			},
		},
		"all listed jails stop": {
			setup: func(f *fakeFail2ban) {
				f.onStatus = func() { f.stop("sshd", "dovecot") }
			},
			wantErr: "no active jails",
		},
		"no jails": {
			setup:   func(f *fakeFail2ban) { f.stop("sshd", "dovecot") },
			wantErr: "list jails: no active jails",
		},
		"only a jail that ndsudo rejects": {
			setup: func(f *fakeFail2ban) {
				f.stop("sshd", "dovecot")
				f.addRejected("web@site")
			},
			wantErr: `list jails: all active jails have unsupported characters in their names: ["web@site"]`,
		},
		"failed list command": {
			setup:   func(f *fakeFail2ban) { f.statusErr = errors.New("command failed") },
			wantErr: "list jails: command failed",
		},
		"failed jail command": {
			setup:   func(f *fakeFail2ban) { f.jailErrs["sshd"] = errors.New("command failed") },
			wantErr: `query jail "sshd": command failed`,
		},
		"jail status without counts": {
			setup:   func(f *fakeFail2ban) { f.jails["sshd"] = "Status for the jail: sshd" },
			wantErr: `query jail "sshd": no "Currently failed" in the fail2ban-client output`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f2b := newFakeFail2ban()
			tc.setup(f2b)
			err := newTestCollector(f2b).Check(t.Context())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	f2b := newFakeFail2ban()
	c := newTestCollector(f2b)
	require.NoError(t, c.Check(t.Context()))

	f2b.jails["dovecot"] = jailOutput(0, 7)
	assert.Equal(t, map[string]float64{
		`jail_currently_failed{jail="dovecot"}`: 0,
		`jail_currently_banned{jail="dovecot"}`: 7,
		`jail_currently_failed{jail="sshd"}`:    10,
		`jail_currently_banned{jail="sshd"}`:    30,
	}, collectSeries(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Collect_FailedJailFailsCollection(t *testing.T) {
	f2b := newFakeFail2ban()
	c := newTestCollector(f2b)
	require.NoError(t, c.Check(t.Context()))

	f2b.jailErrs["sshd"] = errors.New("command failed")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, f2b.jailErrs["sshd"])

	delete(f2b.jailErrs, "sshd")
	assert.Len(t, collectSeries(t, c), 4)
}

func TestCollector_Collect_UnusualJailNames(t *testing.T) {
	var log bytes.Buffer
	f2b := newFakeFail2ban()
	c := newTestCollector(f2b)
	c.Logger = logger.NewWithWriter(&log)

	for _, name := range []string{" pad ", "-dash", "a,b", "k=v:1/2.3_4", "my jail"} {
		f2b.jails[name] = jailOutput(1, 2)
	}
	f2b.addRejected("café", "web@site")

	for range 2 {
		assert.Equal(
			t,
			[]string{" pad ", "-dash", "a,b", "dovecot", "k=v:1/2.3_4", "my jail", "sshd"},
			collectedJails(t, c),
		)
	}
	assert.Equal(t, 1, f2b.lists, "known jails need no new list")
	assert.Equal(t, 1, strings.Count(log.String(), "skipping jails"), log.String())
	assert.Contains(t, log.String(), "web@site")
	assert.Contains(t, log.String(), "café")
}

func TestCollector_Collect_JailDiscovery(t *testing.T) {
	f2b := newFakeFail2ban()
	c := newTestCollector(f2b)
	now := time.Now()
	c.now = func() time.Time { return now }

	for _, step := range []struct {
		name      string
		change    func()
		elapsed   time.Duration
		wantJails []string
		wantLists int
	}{
		{
			name:      "first collection",
			wantJails: []string{"dovecot", "sshd"},
			wantLists: 1,
		},
		{
			name:      "new jail before the discovery interval ends",
			change:    func() { f2b.jails["sshd_extra"] = jailOutput(1, 2) },
			elapsed:   discoveryInterval,
			wantJails: []string{"dovecot", "sshd"},
			wantLists: 1,
		},
		{
			name:      "new jail after the discovery interval ends",
			elapsed:   time.Second,
			wantJails: []string{"dovecot", "sshd", "sshd_extra"},
			wantLists: 2,
		},
		{
			name: "jail replaced with another one",
			change: func() {
				f2b.stop("sshd")
				f2b.jails["nginx"] = jailOutput(3, 4)
			},
			wantJails: []string{"dovecot", "sshd_extra"},
			wantLists: 2,
		},
		{
			name:      "collection after a jail is gone",
			wantJails: []string{"dovecot", "nginx", "sshd_extra"},
			wantLists: 3,
		},
		{
			name:      "known jails",
			wantJails: []string{"dovecot", "nginx", "sshd_extra"},
			wantLists: 3,
		},
	} {
		if step.change != nil {
			step.change()
		}
		now = now.Add(step.elapsed)
		assert.Equal(t, step.wantJails, collectedJails(t, c), step.name)
		assert.Equal(t, step.wantLists, f2b.lists, step.name)
	}
}

// The charts of a jail go away with the first collection that does not find it.
func TestCollector_Collect_StoppedJailCharts(t *testing.T) {
	f2b := newFakeFail2ban()
	f2b.jails = map[string]string{
		"sshd":       jailOutput(1, 2),
		"sshd_extra": jailOutput(3, 4),
	}
	c := newTestCollector(f2b)
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// collectCharts returns the created charts by jail and the removed charts.
	collectCharts := func() (created map[string][]string, removed []string) {
		t.Helper()
		collectSeries(t, c)
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		created = make(map[string][]string)
		for _, action := range attempt.Plan().Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				created[a.Labels["jail"]] = append(created[a.Labels["jail"]], a.ChartID)
			case chartengine.RemoveChartAction:
				removed = append(removed, a.ChartID)
			}
		}
		require.NoError(t, attempt.Commit())
		return created, removed
	}

	charts, removed := collectCharts()
	require.NotEmpty(t, charts["sshd"])
	require.NotEmpty(t, charts["sshd_extra"])
	require.Empty(t, removed)

	f2b.stop("sshd")
	_, removed = collectCharts()
	assert.ElementsMatch(t, charts["sshd"], removed)

	f2b.jails["sshd"] = jailOutput(1, 2)
	created, removed := collectCharts()
	assert.ElementsMatch(t, charts["sshd"], created["sshd"])
	assert.Empty(t, removed)

	f2b.stop("sshd", "sshd_extra")
	_, removed = collectCharts()
	assert.ElementsMatch(t, slices.Concat(charts["sshd"], charts["sshd_extra"]), removed)
}

func TestCollector_Collect_Canceled(t *testing.T) {
	for name, tc := range map[string]struct {
		cancelOn    string
		wantLists   int
		wantQueries int
	}{
		"before the list command": {
			cancelOn: "start",
		},
		"during the list command": {
			cancelOn:  "list",
			wantLists: 1,
		},
		"during the first jail command": {
			cancelOn:    "dovecot",
			wantLists:   1,
			wantQueries: 1,
		},
		"during the last jail command": {
			cancelOn:    "sshd",
			wantLists:   1,
			wantQueries: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f2b := newFakeFail2ban()
			switch tc.cancelOn {
			case "start":
				cancel()
			case "list":
				f2b.onStatus = cancel
			default:
				f2b.onJailStatus = func(jail string) {
					if jail == tc.cancelOn {
						cancel()
					}
				}
			}

			require.ErrorIs(t, newTestCollector(f2b).Collect(ctx), context.Canceled)
			assert.Equal(t, tc.wantLists, f2b.lists)
			assert.Equal(t, tc.wantQueries, f2b.queries)
		})
	}
}

func newTestCollector(client fail2banClient) *Collector {
	c := New()
	c.client = client
	return c
}

func collectSeries(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	series, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	return series
}

func collectedJails(t *testing.T, c *Collector) []string {
	t.Helper()
	collectSeries(t, c)
	jails := make(map[string]bool)
	c.MetricStore().Read().ForEachSeries(func(_ string, labels metrix.LabelView, _ float64) {
		jail, _ := labels.Get("jail")
		jails[jail] = true
	})
	return slices.Sorted(maps.Keys(jails))
}

// fakeFail2ban is a Fail2ban server. Like the real one, it lists the jails in alphabetical order.
type fakeFail2ban struct {
	jails     map[string]string // status output by jail
	statusErr error
	jailErrs  map[string]error

	onStatus     func() // runs after the list is complete
	onJailStatus func(jail string)

	lists   int
	queries int
}

// newFakeFail2ban returns a server with the jails of testdata/fail2ban-status.txt.
func newFakeFail2ban() *fakeFail2ban {
	return &fakeFail2ban{
		jails: map[string]string{
			"dovecot": string(dataJailStatus),
			"sshd":    string(dataJailStatus),
		},
		jailErrs: make(map[string]error),
	}
}

func (f *fakeFail2ban) stop(jails ...string) {
	for _, jail := range jails {
		delete(f.jails, jail)
	}
}

// addRejected adds jails whose status ndsudo refuses to read.
func (f *fakeFail2ban) addRejected(jails ...string) {
	for _, jail := range jails {
		f.jails[jail] = jailOutput(1, 2)
		f.jailErrs[jail] = errors.New("exit status 2 (stderr: invalid characters in parameters)")
	}
}

func (f *fakeFail2ban) status() ([]byte, error) {
	f.lists++
	output := fmt.Sprintf("Status\n|- Number of jail:\t%d\n`- Jail list:\t%s\n",
		len(f.jails), strings.Join(slices.Sorted(maps.Keys(f.jails)), ", "))
	if f.onStatus != nil {
		f.onStatus()
	}
	return []byte(output), f.statusErr
}

func (f *fakeFail2ban) jailStatus(jail string) ([]byte, error) {
	f.queries++
	if f.onJailStatus != nil {
		f.onJailStatus(jail)
	}
	if err := f.jailErrs[jail]; err != nil {
		return nil, err
	}
	output, ok := f.jails[jail]
	if !ok {
		return nil, errJailNotFound
	}
	return []byte(output), nil
}

func jailOutput(failed, banned int) string {
	return fmt.Sprintf(
		"|- Filter\n|  |- Currently failed:\t%d\n`- Actions\n   |- Currently banned:\t%d\n",
		failed,
		banned,
	)
}
