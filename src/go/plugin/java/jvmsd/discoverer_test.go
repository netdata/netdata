// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func newDiscoverers(t *testing.T, apps *Applications, probe func(context.Context) error, source string) model.Discoverer {
	t.Helper()
	registry := Registry(apps, probe)
	require.Equal(t, []string{"jvm"}, registry.Types())
	desc, _ := registry.Get("jvm")
	cfg, err := desc.ParseJSONConfig([]byte(`{}`))
	require.NoError(t, err)
	discoverers, err := desc.NewDiscoverers(cfg, model.PipelineInfo{
		Source: source,
	})
	require.NoError(t, err)
	require.Len(t, discoverers, 1)
	return discoverers[0]
}

func TestDiscover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, c := newTestApplications()
		ctx, cancel := context.WithCancel(t.Context())
		start := func(source string) (<-chan []model.TargetGroup, <-chan struct{}) {
			d := newDiscoverers(t, a, nil, source)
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

		first, firstDone := start("file=/etc/jvm.conf")
		require.Nil(t, receive(first), "an empty group would remove all jobs")
		orders := []jvm.Process{java(alice, "orders", time.Hour)}
		a.Listed(orders)
		group := receive(first)
		require.Len(t, group.Targets(), 1)
		require.Equal(t, "discoverer=jvm,host=localhost,file=/etc/jvm.conf", group.Source())
		a.Listed(orders)
		require.Nil(t, receive(first), "nothing has changed")

		// Another pipeline, such as the one after an edit, starts with all targets,
		// also with those that have no JVM at the moment.
		a.Listed(nil)
		c.advance(expiry - 1)
		second, secondDone := start("dyncfg=user")
		later := receive(second)
		require.Equal(t, hashes(group.Targets()), hashes(later.Targets()))
		require.NotSame(t, group.Targets()[0], later.Targets()[0])
		require.NotEqual(t, group.Source(), later.Source())

		// A pipeline that takes nothing holds up neither the list nor the others.
		c.advance(1)
		a.Listed(nil)
		require.Empty(t, receive(second).Targets())
		a.Listed(orders)
		require.Len(t, receive(second).Targets(), 1)

		cancel()
		synctest.Wait()
		<-firstDone
		<-secondDone
		require.Empty(t, a.pipelines)
	})
}

func TestTestReportsWhyNothingIsListed(t *testing.T) {
	probe := func(err error) model.Discoverer {
		return newDiscoverers(t, NewApplications(time.Now), func(context.Context) error { return err }, "")
	}
	run := func(d model.Discoverer, ctx context.Context) error { return d.(dyncfg.Testable).Test(ctx) }
	require.NoError(t, run(probe(nil), t.Context()))

	for want, cause := range map[string]error{
		"the Netdata account cannot see other processes, /proc is mounted with hidepid": jvm.ErrHidden,
		"more than 2048 Java processes":                                        fmt.Errorf("list: %w", jvm.ErrTooMany),
		"Java monitoring has stopped after an internal error, restart Netdata": host.ErrStopped,
		"cannot list the Java processes, the log of Netdata has the reason":    errors.New("open /proc/x"),
	} {
		err := run(probe(cause), t.Context())
		require.ErrorIs(t, err, cause)
		message, ok := dyncfg.PublicMessage(err)
		require.True(t, ok)
		assert.Equal(t, want, message)
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("the user has closed the form")
	cancel(cause)
	require.Equal(t, cause, run(probe(ctx.Err()), ctx))
}
