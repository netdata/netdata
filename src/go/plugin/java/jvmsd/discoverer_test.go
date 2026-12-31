// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

func hashes(targets []model.Target) []uint64 {
	var hashes []uint64
	for _, t := range targets {
		hashes = append(hashes, t.Hash())
	}
	return hashes
}

// newDiscoverers starts from the settings as the discovery passes them.
func newDiscoverers(apps *Applications, list lister, pipeline, settings string) ([]model.Discoverer, error) {
	desc, _ := Registry(apps, list).Get("jvm")
	cfg, err := desc.ParseJSONConfig([]byte(settings))
	if err != nil {
		return nil, err
	}
	return desc.NewDiscoverers(cfg, model.PipelineInfo{
		Name:   pipeline,
		Source: "user=test",
	})
}

func newTestDiscoverer(t *testing.T, apps *Applications, list lister, pipeline, settings string) model.Discoverer {
	t.Helper()
	discoverers, err := newDiscoverers(apps, list, pipeline, settings)
	require.NoError(t, err)
	require.Len(t, discoverers, 1)
	return discoverers[0]
}

// loads returns the load of each application with a target.
func loads(group model.TargetGroup) map[string]string {
	loads := make(map[string]string)
	for _, t := range group.Targets() {
		loads[t.(*target).Application] = t.(*target).Load
	}
	return loads
}

func TestDiscover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, c := newTestApplications()
		ctx, cancel := context.WithCancel(t.Context())
		start := func(pipeline, settings string) (<-chan []model.TargetGroup, <-chan struct{}) {
			d := newTestDiscoverer(t, a, nil, pipeline, settings)
			groups, done := make(chan []model.TargetGroup), make(chan struct{})
			go func() { defer close(done); d.Discover(ctx, groups) }()
			synctest.Wait()
			return groups, done
		}
		// receive returns the only group that is sent now.
		receive := func(groups <-chan []model.TargetGroup) model.TargetGroup {
			t.Helper()
			synctest.Wait()
			select {
			case got := <-groups:
				require.Len(t, got, 1)
				require.Equal(t, "sd:jvm", got[0].Provider())
				return got[0]
			default:
				return nil
			}
		}

		first, firstDone := start("jvm", `{}`)
		require.Nil(t, receive(first), "an empty group would remove all jobs")
		orders := []jvm.Process{java(alice, "orders", time.Hour)}
		a.Listed(orders, nil)
		group := receive(first)
		require.Len(t, group.Targets(), 1)
		require.Equal(t, "discoverer=jvm,host=localhost,pipeline=jvm", group.Source())
		require.Equal(t, map[string]string{"orders": "never"}, loads(group))
		a.Listed(orders, nil)
		require.Nil(t, receive(first), "nothing has changed")

		// Another pipeline, such as the one after an edit, starts with all targets,
		// also with those that have no JVM at the moment. It has its own settings.
		a.Listed(nil, nil)
		c.advance(expiry - 1)
		second, secondDone := start("other", `{"load": "runtime", "include": "!bill* *"}`)
		later := receive(second)
		require.Equal(t, hashes(group.Targets()), hashes(later.Targets()))
		require.NotSame(t, group.Targets()[0], later.Targets()[0])
		require.NotEqual(t, group.Source(), later.Source())
		require.Equal(t, map[string]string{"orders": "runtime"}, loads(later))
		require.Equal(t, map[string]string{"orders": "never"}, loads(group))

		// A pipeline that takes nothing holds up neither the list nor the others.
		c.advance(1)
		a.Listed(nil, nil)
		require.Empty(t, receive(second).Targets())
		a.Listed(append(orders, java(alice, "billing", time.Hour)), nil)
		require.Equal(t, map[string]string{"orders": "runtime", "billing": "never"}, loads(receive(second)))

		cancel()
		synctest.Wait()
		<-firstDone
		<-secondDone
		require.Empty(t, a.pipelines)
	})
}

func TestTestReportsWhyNothingIsListed(t *testing.T) {
	failing := func(err error) model.Discoverer {
		list := func(context.Context) ([]jvm.Process, error) { return nil, err }
		return newTestDiscoverer(t, NewApplications(time.Now), list, "", `{"include": "missing"}`)
	}
	run := func(d model.Discoverer, ctx context.Context) error { return d.(dyncfg.Testable).Test(ctx) }

	for _, public := range []error{host.ErrStopped, jvm.ErrHidden, jvm.ErrTooMany} {
		cause := fmt.Errorf("list: %w", public)
		err := run(failing(cause), t.Context())
		require.ErrorIs(t, err, cause)
		message, ok := dyncfg.PublicMessage(err)
		require.True(t, ok)
		require.Equal(t, public.Error(), message)
	}
	private := &fs.PathError{Op: "open", Path: "/run/private", Err: fs.ErrPermission}
	err := run(failing(private), t.Context())
	require.ErrorIs(t, err, private)
	_, ok := dyncfg.PublicMessage(err)
	require.False(t, ok, "the text contains a path")

	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("the user has closed the form")
	cancel(cause)
	require.Equal(t, cause, run(failing(ctx.Err()), ctx))
}

// A file with a wrong setting has no other place that tells the reason.
func TestRefusedSettingsAreLogged(t *testing.T) {
	var log strings.Builder
	apps := NewApplications(time.Now)
	apps.log = logger.NewWithWriter(&log)
	_, err := newDiscoverers(apps, nil, "jvm", `{"load": "runtime", "include": "* !billing"}`)
	requirePublic(t, err, "matches every application")
	require.Contains(
		t,
		log.String(),
		"the service discovery jvm has wrong settings: pattern 1 of include matches every application",
	)
}

// The form hides the rule. A discovery that somebody adds there must work like the one
// from the file.
func TestFormHasTheSettingsOfTheStockFile(t *testing.T) {
	type settings struct {
		Discoverer struct {
			JVM map[string]string `yaml:"jvm"`
		} `yaml:"discoverer"`
		Services []map[string]string `yaml:"services"`
	}
	data, err := os.ReadFile("../config/java/sd/jvm.conf")
	require.NoError(t, err)
	var stock settings
	require.NoError(t, yaml.Unmarshal(data, &stock))

	type option struct {
		Default    any               `json:"default"`
		Properties map[string]option `json:"properties"`
	}
	var form struct {
		Schema option `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &form))
	fields := form.Schema.Properties["discoverer"].Properties["jvm"].Properties
	defaults := defaultConfig()
	require.Equal(
		t,
		map[string]string{"load": string(defaults.Load), "include": *defaults.Include},
		stock.Discoverer.JVM,
	)
	require.Len(t, fields, len(stock.Discoverer.JVM))
	for name, value := range stock.Discoverer.JVM {
		require.Equal(t, value, fields[name].Default, name)
	}
	var services []map[string]string
	data, err = json.Marshal(form.Schema.Properties["services"].Default)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &services))
	require.Equal(t, stock.Services, services)
}
