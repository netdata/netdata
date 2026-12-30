// SPDX-License-Identifier: GPL-3.0-or-later

package sd

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/pipeline"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/stretchr/testify/require"
)

// The end of a run cuts its pipelines. That is no failure of a pipeline, and its jobs are not withdrawn one by one.
func TestGenerationEndDoesNotFailPipeline(t *testing.T) {
	ends := map[string]func(*containment.Authority){
		"run retires":   func(a *containment.Authority) { a.CutTarget(1) },
		"process stops": func(a *containment.Authority) { a.BeginShutdown() },
	}
	phases := map[string]struct {
		constructing, admitted bool
		want                   dyncfg.Status
	}{
		"while constructing":  {constructing: true, want: dyncfg.StatusAccepted},
		"right after admit":   {admitted: true, want: dyncfg.StatusAccepted},
		"while it is running": {want: dyncfg.StatusRunning},
	}
	for endName, end := range ends {
		for phaseName, phase := range phases {
			t.Run(endName+" "+phaseName, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					authority := newTestAttemptAuthority(t)
					var attempts jobmgr.ProcessAttemptAuthority = authority
					if phase.admitted {
						attempts = cutAfterAdmitAuthority{Authority: authority, cut: func() { end(authority) }}
					}
					release := make(chan struct{})
					d, configs, output, _ := newActorDiscovery(t, Config{Attempts: attempts},
						func(pipeline.Config) (sdPipeline, error) {
							if phase.constructing {
								<-release
							}
							return &controlledPipeline{groups: []*confgroup.Group{{
								Source:  "discovered",
								Configs: []confgroup.Config{{"name": "job", "module": "module"}},
							}}}, nil
						})
					configs <- prepareConfigFile("origin", "job")
					if !phase.constructing && !phase.admitted {
						groups := <-output
						require.Len(t, groups, 1)
						require.Len(t, groups[0].Configs, 1)
					}
					synctest.Wait()

					if !phase.admitted {
						end(authority)
					}
					close(release)
					synctest.Wait()

					require.Equal(t, containment.Census{}, authority.Census())
					entry, ok := d.exposed.LookupByKey(testDiscovererTypeNetListeners + ":job")
					require.True(t, ok)
					require.Equal(t, phase.want, entry.Status)
					select {
					case groups := <-output:
						require.Failf(t, "output after the end of the generation", "%+v", groups)
					default:
					}
				})
			})
		}
	}
}

// cutAfterAdmitAuthority ends the generation in the moment between the admission of a pipeline and its start.
type cutAfterAdmitAuthority struct {
	*containment.Authority
	cut func()
}

func (a cutAfterAdmitAuthority) StartProcessAttempt(
	ctx context.Context,
	plan jobmgr.ProcessAttemptPlan,
) (jobmgr.ProcessAttempt, error) {
	if plan.OnContainment != nil && plan.Identity.Key == jobmgr.ProcessAttemptIdentityKey(
		"sd-runtime-logical", testPluginName, testDiscovererTypeNetListeners+":job") {
		work := plan.Work
		plan.Work = func(ctx context.Context, admission jobmgr.ProcessAttemptAdmission) error {
			return work(ctx, cutAfterAdmission{ProcessAttemptAdmission: admission, cut: a.cut})
		}
	}
	return a.Authority.StartProcessAttempt(ctx, plan)
}

type cutAfterAdmission struct {
	jobmgr.ProcessAttemptAdmission
	cut func()
}

func (a cutAfterAdmission) Admit() error {
	err := a.ProcessAttemptAdmission.Admit()
	a.cut()
	return err
}
