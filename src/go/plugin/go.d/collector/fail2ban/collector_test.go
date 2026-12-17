// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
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

func TestCollector_Configuration(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	require.NotNil(t, c.exec)
}

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	require.NoError(t, spec.Validate())
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())

	c := New()
	c.exec = newMockCLI()
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())

	c = New()
	c.exec = newMockCLI()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	cli := newMockCLI()
	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))

	// Reuse the detected jail list, but read fresh values even on the first poll.
	cli.jails["dovecot"] = []byte("Currently failed: 0\nCurrently banned: 7")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 1, cli.discoveries)
	assert.Equal(t, map[string]float64{
		`jail_currently_banned{jail="sshd"}`:    30,
		`jail_currently_failed{jail="sshd"}`:    10,
		`jail_currently_banned{jail="dovecot"}`: 7,
		`jail_currently_failed{jail="dovecot"}`: 0,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_MissingJailAfterCheck(t *testing.T) {
	cli := newMockCLI()
	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))

	delete(cli.jails, "sshd")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`jail_currently_banned{jail="dovecot"}`: 30,
		`jail_currently_failed{jail="dovecot"}`: 10,
	}, got)
}

func TestCollector_PollErrors(t *testing.T) {
	for name, setup := range map[string]func(*mockCLI){
		"cannot list jails":    func(cli *mockCLI) { cli.statusErr = errors.New("status failed") },
		"empty response":       func(cli *mockCLI) { cli.list = nil },
		"empty jail list":      func(cli *mockCLI) { cli.list = []byte("Jail list:") },
		"second command fails": func(cli *mockCLI) { cli.jailErrors["dovecot"] = errors.New("command failed") },
		"missing count":        func(cli *mockCLI) { cli.jails["dovecot"] = []byte("Currently failed: 2") },
		"malformed count": func(cli *mockCLI) {
			cli.jails["dovecot"] = []byte("Currently failed: 2\nCurrently banned: invalid")
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := newMockCLI()
			setup(cli)
			c := New()
			c.exec = cli
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		})
	}
}

func TestCollector_FailedPollPreservesLastCommit(t *testing.T) {
	cli := newMockCLI()
	c := New()
	c.exec = cli
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cycle.CommitCycleSuccess())

	cli.jails["sshd"] = []byte("Currently failed: 1\nCurrently banned: 2")
	cli.jailErrors["dovecot"] = errors.New("command failed")
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(t.Context()), cli.jailErrors["dovecot"])
	cycle.AbortCycle()

	reader := c.MetricStore().Read(metrix.ReadRaw())
	got, ok := reader.Value("jail_currently_banned", metrix.Labels{"jail": "sshd"})
	require.True(t, ok)
	assert.Equal(t, 30.0, got)
	delete(cli.jailErrors, "dovecot")
	series, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 2.0, series[`jail_currently_banned{jail="sshd"}`])
}

func TestCollector_CanceledPoll(t *testing.T) {
	cli := newMockCLI()
	c := New()
	c.exec = cli
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Zero(t, cli.discoveries)
}

func TestCollector_JailLifecycle(t *testing.T) {
	cli := newMockCLI()
	cli.list = []byte("Jail list: sshd, sshd_extra")
	cli.jails["sshd_extra"] = dataJailStatus
	now := time.Now()
	c := New()
	c.exec = cli
	c.now = func() time.Time { return now }
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	poll := func() (created map[string][]string, removed []string) {
		t.Helper()
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		created = make(map[string][]string)
		for _, action := range attempt.Plan().Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				jail := a.Labels["jail"]
				created[jail] = append(created[jail], a.ChartID)
			case chartengine.RemoveChartAction:
				removed = append(removed, a.ChartID)
			}
		}
		require.NoError(t, attempt.Commit())
		return created, removed
	}

	first, removed := poll()
	require.Empty(t, removed)
	require.NotEmpty(t, first["sshd"])
	require.NotEmpty(t, first["sshd_extra"])

	// The cached jail disappeared. Retire only that jail and force discovery on the next poll.
	delete(cli.jails, "sshd")
	_, removed = poll()
	assert.ElementsMatch(t, first["sshd"], removed)
	cli.list = []byte("Jail list: sshd_extra")
	for range 12 {
		created, removed := poll()
		require.Empty(t, created)
		require.Empty(t, removed)
	}
	assert.Equal(t, 2, cli.discoveries)

	// A scheduled refresh finds a returning jail after the store has aged out its samples.
	cli.list = []byte("Jail list: sshd")
	cli.jails["sshd"] = dataJailStatus
	now = now.Add(5*time.Minute + time.Second)
	created, removed := poll()
	assert.ElementsMatch(t, first["sshd"], created["sshd"])
	assert.ElementsMatch(t, first["sshd_extra"], removed)

	// Removal of the last jail is an empty successful poll, but cannot pass autodetection.
	delete(cli.jails, "sshd")
	_, removed = poll()
	assert.ElementsMatch(t, first["sshd"], removed)
	require.Error(t, c.Check(t.Context()))
}

type mockCLI struct {
	list        []byte
	jails       map[string][]byte
	statusErr   error
	jailErrors  map[string]error
	discoveries int
}

func newMockCLI() *mockCLI {
	return &mockCLI{
		list:       dataStatus,
		jailErrors: make(map[string]error),
		jails: map[string][]byte{
			"sshd":    dataJailStatus,
			"dovecot": dataJailStatus,
		},
	}
}

func (m *mockCLI) status() ([]byte, error) {
	m.discoveries++
	return m.list, m.statusErr
}

func (m *mockCLI) jailStatus(jail string) ([]byte, error) {
	if err := m.jailErrors[jail]; err != nil {
		return nil, err
	}
	data, ok := m.jails[jail]
	if !ok {
		return nil, errJailNotExist
	}
	return data, nil
}
