// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/stretchr/testify/require"
)

const (
	restoreTemplate = "go.d:collector:module"
	restoreJob      = restoreTemplate + ":local2"
	savedPayload    = `{"option_str":"saved"}`
)

// Drive the process input parser and wait for complete responses, including
// rejections. Registrations are observed independently of command replies.
func (f *candidateEchoFixture) send(t *testing.T, uid, args, payload string, code int) string {
	t.Helper()
	var err error
	if payload == "" {
		_, err = fmt.Fprintf(f.input, "FUNCTION %s 5 \"config %s\" 0xFFFF \"user=test\"\n", uid, args)
	} else {
		_, err = fmt.Fprintf(f.input, "FUNCTION_PAYLOAD %s 5 \"config %s\" 0xFFFF \"user=test\" application/json\n%s\nFUNCTION_PAYLOAD_END\n", uid, args, payload)
	}
	require.NoError(t, err)
	var result string
	require.Eventually(t, func() bool {
		_, body, ok := strings.Cut(f.output.String(), "FUNCTION_RESULT_BEGIN "+uid+" ")
		if !ok {
			return false
		}
		result, _, ok = strings.Cut(body, "FUNCTION_RESULT_END")
		return ok
	}, 3*time.Second, time.Millisecond, "waiting for %s", uid)
	require.True(t, strings.HasPrefix(result, fmt.Sprintf("%d ", code)), "%s returned %s", uid, result)
	_, body, _ := strings.Cut(result, "\n")
	return strings.TrimSpace(body)
}

func (f *candidateEchoFixture) registration(t *testing.T, id, role string, count int) string {
	t.Helper()
	var generation string
	require.Eventually(t, func() bool {
		n := 0
		for _, line := range strings.Split(f.output.String(), "\n") {
			if !strings.HasPrefix(line, "CONFIG "+id+" create ") {
				continue
			}
			_, suffix, _ := strings.Cut(line, " restore-v1 ")
			g, action, ok := strings.Cut(suffix, " ")
			if ok && action == role {
				n++
				generation = g
			}
		}
		return n >= count
	}, 4*time.Second, time.Millisecond, "waiting for %s %s", id, role)
	return generation
}

func (f *candidateEchoFixture) assertOption(t *testing.T, uid, id, gen, value string) {
	t.Helper()
	body := f.send(t, uid, id+" get restore-v1 "+gen+" 99", "", 200)
	var config collectorapi.MockConfiguration
	require.NoError(t, json.Unmarshal([]byte(body), &config))
	require.Equal(t, value, config.OptionStr)
}

func TestCollectorRestoreStartup(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for _, version := range []string{"v1", "v2"} {
		for _, single := range []bool{false, true} {
			for _, selection := range []string{"file", "saved"} {
				for _, policy := range []string{"enabled", "disabled"} {
					t.Run(fmt.Sprintf("%s/single=%t/%s/%s", version, single, selection, policy), func(t *testing.T) {
						configs := continuationConfigs(false)[:1]
						id := restoreJob
						if single {
							id = restoreTemplate
							configs[0].SetName("module")
						}
						state := &continuationCollectorState{}
						f := newCandidateProcessFixture(t, version, false, state, configs, false, single)
						gen := f.registration(t, id, "request", 1)
						f.send(t, "pending-enable", id+" enable restore-v1 "+gen+" 1", "", 503)
						f.send(t, "legacy-enable", id+" enable", "", 400)
						require.Zero(t, state.inits.Load())
						want := configs[0]["option_str"].(string)
						var payload string
						decision := fmt.Sprintf("%s restore %s 2 %s %s", id, gen, policy, selection)
						if selection == "saved" {
							want, payload = "saved", savedPayload
							if !single {
								parent := f.registration(t, restoreTemplate, "template", 1)
								decision = fmt.Sprintf(
									"%s restore %s 2 %s saved local2",
									restoreTemplate,
									parent,
									policy,
								)
								gen = "s2"
							}
						}
						code := 202
						if policy == "disabled" {
							code = 298
						}
						f.send(t, "adopt", decision, payload, code)
						if selection == "saved" {
							require.Equal(t, gen, f.registration(t, id, "publish", 1))
						}
						if policy == "enabled" {
							f.output.waitContains(t, "CONFIG "+id+" status running restore-v1 "+gen)
						}
						f.send(t, "duplicate", decision, payload, code)
						f.assertOption(t, "inspect", id, gen, want)
						if policy == "disabled" {
							require.Zero(t, state.inits.Load())
							f.send(t, "start", id+" enable restore-v1 "+gen+" 3", "", 202)
							f.output.waitContains(t, "CONFIG "+id+" status running restore-v1 "+gen)
						}
						require.Equal(t, []string{want}, state.checked())
						require.EqualValues(t, 1, state.inits.Load())
						if version == "v2" {
							require.EqualValues(t, 1, state.active.Load())
						}
					})
				}
			}
		}
	}
}

func TestCollectorRestoreRejectedChildRepair(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct{ selection, payload string }{
		"untransmittable": {"blocked", ""},
		"wrong type":      {"saved", `{"option_str":["bad"]}`},
		"invalid JSON":    {"saved", "option_str: yaml"},
		"missing":         {"saved", ""},
	} {
		t.Run(name, func(t *testing.T) {
			state := &continuationCollectorState{}
			f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
			parent := f.registration(t, restoreTemplate, "template", 1)
			decision := restoreTemplate + " restore " + parent + " 1 enabled " + tc.selection + " local2"
			f.send(t, "block", decision, tc.payload, 422)
			require.Equal(t, "s1", f.registration(t, restoreJob, "publish", 1))
			f.send(t, "unavailable", restoreJob+" get restore-v1 s1 2", "", 503)
			f.send(t, "disabled", restoreJob+" disable restore-v1 s1 3", "", 200)
			f.send(t, "bad-correction", restoreJob+" update restore-v1 s1 4", `{"option_str":["bad"]}`, 400)
			f.send(t, "blocked-enable", restoreJob+" enable restore-v1 s1 5", "", 503)
			f.send(t, "blocked-restart", restoreJob+" restart restore-v1 s1 6", "", 503)
			f.send(t, "correct", restoreJob+" update restore-v1 s1 7", savedPayload, 200)
			f.assertOption(t, "corrected", restoreJob, "s1", "saved")
			require.Zero(t, state.inits.Load())
			f.send(t, "enable", restoreJob+" enable restore-v1 s1 8", "", 202)
			f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 s1")
			require.Equal(t, []string{"saved"}, state.checked())
			f.send(t, "remove", restoreJob+" remove restore-v1 s1 9", "", 200)
			f.output.waitContains(t, "CONFIG "+restoreJob+" delete restore-v1 s1")
			f.send(t, "stale", decision, tc.payload, 503)
			f.send(t, "add", restoreTemplate+" add local2 restore-v1 "+parent+" 10", savedPayload, 202)
			require.Equal(t, "a10", f.registration(t, restoreJob, "added", 1))
			f.send(t, "late", restoreJob+" enable restore-v1 s1 11", "", 503)
			f.send(t, "add-policy", restoreJob+" restore a10 12 disabled current", "", 298)
			require.Equal(t, []string{"saved"}, state.checked())
		})
	}
}

func TestCollectorRestoreSavedFailureDoesNotTryFile(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{
		check: func(context.Context, string) error { return errors.New("unavailable") },
	}
	f := newCandidateProcessFixture(t, "v2", false, state, continuationConfigs(true), false, false)
	f.registration(t, restoreJob, "request", 1)
	parent := f.registration(t, restoreTemplate, "template", 1)
	decision := restoreTemplate + " restore " + parent + " 1 enabled saved local2"
	f.send(t, "restore", decision, savedPayload, 202)
	f.output.waitContains(t, "CONFIG "+restoreJob+" status failed restore-v1 s1")
	f.send(t, "replay", decision, savedPayload, 202)
	f.assertOption(t, "saved", restoreJob, "s1", "saved")
	require.Equal(t, []string{"saved"}, state.checked())
}

func TestCollectorRestoreSupersedingPolicy(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for mode, single := range map[string]bool{"template": false, "single": true} {
		t.Run(mode, func(t *testing.T) {
			state := &continuationCollectorState{}
			configs := continuationConfigs(false)[:1]
			if single {
				configs[0].SetName("module")
			} else {
				configs = nil
			}
			f := newCandidateProcessFixture(t, "v2", false, state, configs, false, single)
			id, role := restoreTemplate, "request"
			suffix := " saved"
			if !single {
				id, role = restoreJob, "template"
				suffix += " local2"
			}
			gen := f.registration(t, restoreTemplate, role, 1)
			prefix := restoreTemplate + " restore " + gen
			f.send(t, "first", prefix+" 10 enabled"+suffix, savedPayload, 202)
			first := f.registration(t, id, "publish", 1)
			f.output.waitContains(t, "CONFIG "+id+" status running restore-v1 "+first)
			f.send(t, "disable", prefix+" 11 disabled"+suffix, savedPayload, 298)
			next := f.registration(t, id, "publish", 2)
			if single {
				require.Equal(t, first, next)
			} else {
				require.Equal(t, "s11", next)
				f.send(t, "old-handle", id+" restart restore-v1 "+first+" 12", "", 503)
			}
			f.send(t, "late", prefix+" 10 enabled"+suffix, savedPayload, 503)
			f.assertOption(t, "inspect", id, next, "saved")
			require.Equal(t, []string{"saved"}, state.checked())
			f.send(t, "enable", id+" enable restore-v1 "+next+" 13", "", 202)
			require.Eventually(t, func() bool { return len(state.checked()) == 2 }, time.Second, time.Millisecond)
			f.send(t, "again", prefix+" 14 disabled"+suffix, savedPayload, 503)
			require.Equal(t, []string{"saved", "saved"}, state.checked())
		})
	}
}

func TestCollectorRestoreTemplateBeforeFile(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	synctest.Test(t, func(t *testing.T) {
		state := &continuationCollectorState{}
		f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
		parent := f.registration(t, restoreTemplate, "template", 1)
		f.send(t, "first", restoreTemplate+" restore "+parent+" 10 enabled saved local2", savedPayload, 202)
		f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 s10")
		configs := continuationConfigs(false)
		configs[1].SetName("witness")
		(&continuationFixture{t: t, batches: f.batches}).observe(configs)
		f.registration(t, restoreTemplate+":witness", "request", 1)
		// Both jobs were in the same inventory batch, but use distinct lanes.
		synctest.Wait()
		f.assertOption(t, "inspect", restoreJob, "s10", "saved")
		f.assertRegistrations(t, 1)
		require.Equal(t, []string{"saved"}, state.checked())
	})
}

func TestCollectorRestoreReplacementFencesOldCommands(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{}
	configs := continuationConfigs(false)
	f := newCandidateProcessFixture(t, "v2", false, state, configs[:1], false, false)
	old := f.registration(t, restoreJob, "request", 1)
	(&continuationFixture{t: t, batches: f.batches}).observe(configs[1:])
	next := f.registration(t, restoreJob, "request", 2)
	require.NotEqual(t, old, next)
	f.send(t, "stale", restoreJob+" restore "+old+" 1 enabled file", "", 503)
	f.send(t, "adopt", restoreJob+" restore "+next+" 2 disabled file", "", 298)
	for _, command := range []string{"enable", "restart", "disable", "remove", "update"} {
		f.send(t, command, restoreJob+" "+command+" restore-v1 "+old+" 3", "", 503)
	}
	f.assertOption(t, "inspect", restoreJob, next, configs[1]["option_str"].(string))
	require.Zero(t, state.inits.Load())
}

func TestCollectorRestoreBlockedFileRepair(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for policy, code := range map[string]int{"disabled": 200, "enabled": 202, "unknown": 503} {
		t.Run(policy, func(t *testing.T) {
			state := &continuationCollectorState{}
			configs := continuationConfigs(false)[:1]
			configs[0].SetName("module")
			f := newCandidateProcessFixture(t, "v2", false, state, configs, false, true)
			gen := f.registration(t, restoreTemplate, "request", 1)
			f.send(t, "block", restoreTemplate+" restore "+gen+" 1 "+policy+" blocked", "", 422)
			f.assertOption(t, "reference", restoreTemplate, gen, configs[0]["option_str"].(string))
			f.send(t, "restart", restoreTemplate+" restart restore-v1 "+gen+" 2", "", 503)
			f.send(t, "enable", restoreTemplate+" enable restore-v1 "+gen+" 3", "", 503)
			require.Zero(t, state.inits.Load())
			f.send(t, "repair", restoreTemplate+" update restore-v1 "+gen+" 4", savedPayload, code)
			if code == 202 {
				f.output.waitContains(t, "CONFIG "+restoreTemplate+" status running restore-v1 "+gen)
				require.Equal(t, []string{"saved"}, state.checked())
			} else {
				require.Zero(t, state.inits.Load())
			}
			if code == 503 {
				f.send(t, "disable", restoreTemplate+" disable restore-v1 "+gen+" 5", "", 503)
			} else {
				f.assertOption(t, "corrected", restoreTemplate, gen, "saved")
			}
		})
	}
}

func TestCollectorRestoreAddCrossesFile(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{}
	f := newCandidateProcessFixture(t, "v2", false, state, continuationConfigs(false)[:1], false, false)
	parent := f.registration(t, restoreTemplate, "template", 1)
	file := f.registration(t, restoreJob, "request", 1)
	prefix := restoreTemplate + " add local2 restore-v1 " + parent
	f.send(t, "invalid", prefix+" 1", `{"option_str":[]}`, 400)
	require.Equal(t, file, f.registration(t, restoreJob, "request", 2))
	_, after, ok := strings.Cut(f.output.String(), "FUNCTION_RESULT_BEGIN invalid ")
	require.True(t, ok)
	require.Contains(t, after, "restore-v1 "+file+" request")
	f.send(t, "valid", prefix+" 2", savedPayload, 202)
	require.Equal(t, "a2", f.registration(t, restoreJob, "added", 1))
	f.send(t, "late-file", restoreJob+" restore "+file+" 3 enabled file", "", 503)
	require.Zero(t, state.inits.Load())
	f.send(t, "enable", restoreJob+" restore a2 4 enabled current", "", 202)
	f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 a2")
	require.Equal(t, []string{"saved"}, state.checked())
}

func TestCollectorRestoreStockRelist(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct {
		id, suffix string
		single     bool
	}{
		"named":  {id: restoreJob, suffix: " unlist"},
		"single": {id: restoreTemplate, single: true},
	} {
		t.Run(name, func(t *testing.T) {
			configs := continuationConfigs(true)
			for _, config := range configs {
				config.SetSourceType(confgroup.TypeStock)
				if tc.single {
					config.SetName("module")
				}
			}
			first := configs[0]["option_str"].(string)
			state := &continuationCollectorState{check: func(_ context.Context, option string) error {
				if option == first {
					return errors.New("unavailable")
				}
				return nil
			}}
			f := newCandidateProcessFixture(t, "v2", false, state, configs, false, tc.single)
			old := f.registration(t, tc.id, "request", 1)
			f.send(t, "start", tc.id+" restore "+old+" 1 enabled file", "", 202)
			f.output.waitContains(t, "CONFIG "+tc.id+" delete restore-v1 "+old+tc.suffix+"\n")
			gen := f.registration(t, tc.id, "publish", 1)
			require.NotEqual(t, old, gen)
			f.output.waitContains(t, "CONFIG "+tc.id+" status running restore-v1 "+gen)
			f.send(t, "stale", tc.id+" disable restore-v1 "+old+" 2", "", 503)
			f.assertOption(t, "inspect", tc.id, gen, configs[1]["option_str"].(string))
			require.Equal(t, []string{first, configs[1]["option_str"].(string)}, state.checked())
		})
	}
}

func TestCollectorRestoreStockHiddenDisable(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct {
		wait    time.Duration
		sibling bool
	}{
		"before retry":   {},
		"during retry":   {wait: 7 * time.Second},
		"during sibling": {sibling: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				configs := continuationConfigs(true)
				if !tc.sibling {
					configs = configs[:1]
				}
				for _, cfg := range configs {
					cfg.SetSourceType(confgroup.TypeStock)
					cfg["autodetection_retry"] = 6
				}
				inFlight := tc.wait > 0 || tc.sibling
				canceled := make(chan struct{})
				state := &continuationCollectorState{}
				state.check = func(ctx context.Context, _ string) error {
					switch state.inits.Load() {
					case 1:
						return errors.New("unavailable")
					case 2:
						if inFlight {
							<-ctx.Done()
							close(canceled)
							return ctx.Err()
						}
					}
					return nil
				}
				f := newCandidateProcessFixture(t, "v2", false, state, configs, false, false)
				gen := f.registration(t, restoreJob, "request", 1)
				command := restoreJob + " restore " + gen
				f.send(t, "start", command+" 1 enabled file", "", 202)
				f.output.waitContains(t, "CONFIG "+restoreJob+" delete restore-v1 "+gen)
				want := int32(1)
				if inFlight {
					want++
					time.Sleep(tc.wait)
					synctest.Wait()
				}
				require.Equal(t, want, state.inits.Load())
				f.send(t, "off", command+" 2 disabled current", "", 298)
				synctest.Wait()
				if inFlight {
					select {
					case <-canceled:
					default:
						t.Error("retry check was not canceled")
					}
				}
				f.send(t, "duplicate", command+" 2 disabled current", "", 298)
				f.send(t, "stale", command+" 1 enabled file", "", 503)
				f.send(t, "get", restoreJob+" get restore-v1 "+gen+" 3", "", 404)
				f.send(t, "hidden", restoreJob+" enable restore-v1 "+gen+" 3", "", 503)
				time.Sleep(12 * time.Second)
				synctest.Wait()
				require.Equal(t, want, state.inits.Load())
				require.Zero(t, state.maxActive.Load())
				require.Equal(t, 1, strings.Count(f.output.String(), "CONFIG "+restoreJob+" create "))
				require.Equal(t, 1, strings.Count(f.output.String(), "CONFIG "+restoreJob+" delete restore-v1 "+gen+" unlist\n"))
				f.send(t, "on", command+" 4 enabled current", "", 202)
				next := f.registration(t, restoreJob, "publish", 1)
				require.NotEqual(t, gen, next)
				f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 "+next)
				f.send(t, "obsolete", command+" 5 disabled current", "", 503)
				require.Equal(t, want+1, state.inits.Load())
			})
		})
	}
}

func TestCollectorRestoreAddOverHiddenStock(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	for name, tc := range map[string]struct {
		inFlight bool
		sibling  bool
	}{
		"scheduled retry":   {},
		"in-flight retry":   {inFlight: true},
		"in-flight sibling": {inFlight: true, sibling: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				configs := continuationConfigs(true)
				if !tc.sibling {
					configs = configs[:1]
				}
				for _, cfg := range configs {
					cfg.SetSourceType(confgroup.TypeStock)
					cfg["autodetection_retry"] = 6
				}
				canceled := make(chan struct{})
				state := &continuationCollectorState{}
				state.check = func(ctx context.Context, option string) error {
					if option == "saved" {
						return nil
					}
					if tc.inFlight && state.inits.Load() == 2 {
						<-ctx.Done()
						close(canceled)
						return ctx.Err()
					}
					return errors.New("unavailable")
				}
				f := newCandidateProcessFixture(t, "v2", false, state, configs, false, false)
				parent := f.registration(t, restoreTemplate, "template", 1)
				gen := f.registration(t, restoreJob, "request", 1)
				f.send(t, "start", restoreJob+" restore "+gen+" 1 enabled file", "", 202)
				f.output.waitContains(t, "CONFIG "+restoreJob+" delete restore-v1 "+gen+" unlist\n")
				add := restoreTemplate + " add local2 restore-v1 "
				f.send(t, "wrong-template", add+gen+" 2", savedPayload, 503)
				f.send(t, "stale", add+parent+" 1", savedPayload, 503)
				f.send(t, "invalid", add+parent+" 2", `{"option_str":[]}`, 400)
				if !tc.sibling {
					time.Sleep(7 * time.Second)
				}
				synctest.Wait()
				require.Equal(t, int32(2), state.inits.Load(), "rejected Add must preserve retry authority")
				trials := state.checked()
				require.Len(t, trials, 2)
				select {
				case <-canceled:
					t.Fatal("rejected Add interrupted a stock check")
				default:
				}
				require.Equal(t, 1, strings.Count(f.output.String(), "CONFIG "+restoreJob+" create "))
				f.send(t, "valid", add+parent+" 3", savedPayload, 202)
				require.Equal(t, "a3", f.registration(t, restoreJob, "added", 1))
				synctest.Wait()
				if tc.inFlight {
					select {
					case <-canceled:
					default:
						t.Error("stock check survived accepted Add")
					}
				}
				f.send(t, "late", restoreJob+" restore "+gen+" 4 disabled current", "", 503)
				f.send(t, "duplicate", add+parent+" 4", savedPayload, 400)
				time.Sleep(12 * time.Second)
				synctest.Wait()
				require.Equal(t, int32(2), state.inits.Load(), "Add must wait for policy and cancel stock retries")
				require.Zero(t, state.maxActive.Load())
				f.send(t, "policy", restoreJob+" restore a3 5 enabled current", "", 202)
				f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 a3")
				require.Equal(t, int32(3), state.inits.Load())
				require.Equal(t, append(trials, "saved"), state.checked())
				f.assertOption(t, "inspect", restoreJob, "a3", "saved")
			})
		})
	}
}

func TestCollectorRestoreStockHiddenWithdrawal(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	synctest.Test(t, func(t *testing.T) {
		configs := continuationConfigs(true)[:1]
		configs[0].SetSourceType(confgroup.TypeStock)
		configs[0]["autodetection_retry"] = 6
		state := &continuationCollectorState{check: func(context.Context, string) error { return errors.New("unavailable") }}
		f := newCandidateProcessFixture(t, "v2", false, state, configs, false, false)
		gen := f.registration(t, restoreJob, "request", 1)
		f.send(t, "start", restoreJob+" restore "+gen+" 1 enabled file", "", 202)
		deletion := "CONFIG " + restoreJob + " delete restore-v1 " + gen
		f.output.waitContains(t, deletion+" unlist\n")
		time.Sleep(7 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), state.inits.Load())
		require.Equal(t, 1, strings.Count(f.output.String(), deletion))
		f.batches <- []*confgroup.Group{{Source: configs[0].Source()}}
		f.output.waitContains(t, deletion+"\n")
		f.send(t, "obsolete", restoreJob+" restore "+gen+" 2 enabled current", "", 503)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), state.inits.Load())
	})
}

func TestCollectorRestoreStockHiddenHandoff(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	f := newIdentityFixture(t, false)
	f.named.Configs[0].SetSourceType(confgroup.TypeStock)
	f.observe(f.named)
	registration := (&candidateEchoFixture{output: &candidateEchoOutput{processSynchronizedBuffer: f.output}}).registration
	gen := registration(t, namedID, "request", 1)
	require.Equal(t, 202, f.command([]string{namedID, "restore", gen, "1", "enabled", "file"}, ""))
	deletion := "CONFIG " + namedID + " delete restore-v1 " + gen
	f.output.waitContains(t, deletion+" unlist\n")
	f.observe(f.single)
	f.requireConflict()
	require.NotContains(t, f.output.String(), "CONFIG "+singleID+" create")
	f.observe(&confgroup.Group{Source: f.named.Source})
	next := registration(t, singleID, "request", 1)
	_, tail, deleted := strings.Cut(f.output.String(), deletion+"\n")
	require.True(t, deleted)
	require.Contains(t, tail, "CONFIG "+singleID+" create")
	require.Equal(t, 404, f.command([]string{namedID, "restore", gen, "2", "enabled", "current"}, ""))
	require.Equal(t, 298, f.command([]string{singleID, "restore", next, "3", "disabled", "file"}, ""))
	require.Equal(t, []string{"named"}, f.state.checked())
}

func TestCollectorRestoreStockFailedRestart(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	configs := continuationConfigs(true)[:1]
	configs[0].SetSourceType(confgroup.TypeStock)
	configs[0]["autodetection_retry"] = 60
	state := &continuationCollectorState{}
	state.check = func(context.Context, string) error {
		err := errors.New("unavailable")
		if state.inits.Load() == 1 {
			return collectorapi.TemporaryError(err)
		}
		return err
	}
	f := newCandidateProcessFixture(t, "v2", false, state, configs, false, false)
	gen := f.registration(t, restoreJob, "request", 1)
	f.send(t, "start", restoreJob+" restore "+gen+" 1 enabled file", "", 202)
	f.output.waitContains(t, "CONFIG "+restoreJob+" status failed restore-v1 "+gen)
	f.send(t, "retry", restoreJob+" restart restore-v1 "+gen+" 2", "", 422)
	f.output.waitContains(t, "CONFIG "+restoreJob+" delete restore-v1 "+gen+" unlist\n")
	f.send(t, "off", restoreJob+" restore "+gen+" 3 disabled current", "", 298)
	require.Equal(t, int32(2), state.inits.Load())
}

func TestCollectorRestoreLiveCommands(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{check: func(_ context.Context, option string) error {
		if option == "rejected" {
			return errors.New("unavailable")
		}
		return nil
	}}
	f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
	parent := f.registration(t, restoreTemplate, "template", 1)
	f.send(t, "start", restoreTemplate+" restore "+parent+" 1 enabled saved local2", savedPayload, 202)
	f.output.waitContains(t, "CONFIG "+restoreJob+" status running restore-v1 s1")
	f.send(t, "test", restoreJob+" test restore-v1 s1 2", `{"option_str":"test"}`, 200)
	f.send(t, "reject", restoreJob+" update restore-v1 s1 3", `{"option_str":"rejected"}`, 422)
	f.assertOption(t, "inspect", restoreJob, "s1", "saved")
	f.send(t, "replace", restoreJob+" update restore-v1 s1 4", `{"option_str":"changed"}`, 202)
	require.Eventually(t, func() bool {
		return strings.Count(f.output.String(), "CONFIG "+restoreJob+" status running restore-v1 s1") >= 3
	}, time.Second, time.Millisecond)
	f.send(t, "stale-restart", restoreJob+" restart restore-v1 s1 3", "", 503)
	f.send(t, "restart", restoreJob+" restart restore-v1 s1 5", "", 200)
	f.assertOption(t, "changed", restoreJob, "s1", "changed")
	require.Equal(t, []string{"saved", "test", "rejected", "changed", "changed"}, state.checked())
	require.EqualValues(t, 1, state.maxActive.Load())
}

func TestCollectorRestoreBlockedTemplatePolicy(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{}
	f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
	parent := f.registration(t, restoreTemplate, "template", 1)
	f.send(t, "blocked", restoreTemplate+" restore "+parent+" 1 enabled blocked local2", "", 422)
	f.registration(t, restoreJob, "publish", 1)
	f.send(t, "disable", restoreJob+" disable restore-v1 s1 2", "", 200)
	f.send(t, "policy", restoreJob+" restore s1 3 disabled blocked", "", 422)
	f.send(t, "retry", restoreJob+" restore s1 3 disabled blocked", "", 422)
	f.send(t, "correct", restoreJob+" update restore-v1 s1 4", savedPayload, 200)
	f.assertOption(t, "inspect", restoreJob, "s1", "saved")
	require.Zero(t, state.inits.Load(), "a correction must preserve the blocked job's disabled intent")
}

func TestCollectorRestoreRejectedBeforeFile(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{}
	f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
	parent := f.registration(t, restoreTemplate, "template", 1)
	f.send(t, "blocked", restoreTemplate+" restore "+parent+" 1 disabled saved local2", `{"option_str":[]}`, 422)
	f.registration(t, restoreJob, "publish", 1)
	f.send(t, "unavailable", restoreJob+" get restore-v1 s1 2", "", 503)
	configs := continuationConfigs(false)[:1]
	(&continuationFixture{t: t, batches: f.batches}).observe(configs)
	require.Equal(t, "s1", f.registration(t, restoreJob, "publish", 2))
	f.assertOption(t, "inspect", restoreJob, "s1", configs[0]["option_str"].(string))
	f.send(t, "blocked-enable", restoreJob+" enable restore-v1 s1 3", "", 503)
	f.send(t, "blocked-restart", restoreJob+" restart restore-v1 s1 4", "", 503)
	f.send(t, "correct", restoreJob+" update restore-v1 s1 5", savedPayload, 200)
	f.assertOption(t, "corrected", restoreJob, "s1", "saved")
	require.Zero(t, state.inits.Load())
}

func TestCollectorRestoreDuplicateRetainsRetry(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	synctest.Test(t, func(t *testing.T) {
		state := &continuationCollectorState{check: func(context.Context, string) error { return errors.New("unavailable") }}
		f := newCandidateProcessFixture(t, "v2", false, state, nil, false, false)
		parent := f.registration(t, restoreTemplate, "template", 1)
		cmd := restoreTemplate + " restore " + parent + " 1 enabled saved local2"
		payload := `{"option_str":"saved","autodetection_retry":6}`
		f.send(t, "first", cmd, payload, 202)
		f.output.waitContains(t, "CONFIG "+restoreJob+" status failed restore-v1 s1")
		time.Sleep(4 * time.Second)
		f.send(t, "duplicate", cmd, payload, 202)
		synctest.Wait()
		require.Equal(t, []string{"saved"}, state.checked())
		time.Sleep(4 * time.Second)
		synctest.Wait()
		require.Equal(t, []string{"saved", "saved"}, state.checked(), "the original retry deadline must survive the duplicate")
	})
}

func TestCollectorRestoreExcludesAutomaticJobs(t *testing.T) {
	t.Setenv("NETDATA_DYNCFG_RESTORE", "1")
	state := &continuationCollectorState{}
	configs := continuationConfigs(false)[:1]
	f := newCandidateProcessFixture(t, "v2", true, state, configs, false, false)
	f.output.waitContains(t, "CONFIG "+restoreJob+" status running")
	require.NotContains(t, f.output.String(), "restore-v1")
	f.send(t, "disable", restoreJob+" disable", "", 200)
	require.Equal(t, []string{configs[0]["option_str"].(string)}, state.checked())
}
