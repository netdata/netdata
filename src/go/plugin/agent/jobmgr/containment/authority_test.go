// SPDX-License-Identifier: GPL-3.0-or-later

package containment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/stretchr/testify/require"
)

func (at *attempt) stateSnapshot() attemptState {
	if at == nil || at.authority == nil {
		return 0
	}
	at.authority.mu.Lock()
	defer at.authority.mu.Unlock()
	return at.state
}

func TestAuthorityRejectsCanceledClaimBeforeReservingIdentity(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 20*time.Millisecond, nil)
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("test: caller abandoned claim")
	cancel(cause)

	attempt, err := authority.start(ctx, jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJob, "module/job", "module/job"),
		Target:   7,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})

	require.Nil(t, attempt)
	require.ErrorIs(t, err, cause)
	require.Equal(t, Census{}, authority.Census())
}

func TestAuthorityContainsOnlyTheOccupiedIdentity(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 20*time.Millisecond, nil)
	identity := testIdentity(jobmgr.ProcessAttemptJob, "module/job", "module/job")
	entered := make(chan struct{})
	release := make(chan struct{})
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Target:   7,
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			close(entered)
			<-release
			return nil
		},
	})
	require.NoError(t, err)
	<-entered

	_, err = authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Target:   7,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptBusy)

	other, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJob, "module/other", "module/other"),
		Target:   7,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.NoError(t, err)
	require.NoError(t, other.Await(context.Background()))
	<-other.Released()

	require.ErrorIs(
		t,
		authority.SupersedeProcessAttempt(context.Background(), identity),
		jobmgr.ErrProcessAttemptBusy,
	)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptSuperseded)
	require.Equal(t, Census{Active: 1, Contained: 1}, authority.Census())

	close(release)
	<-attempt.Released()
	require.Equal(t, Census{}, authority.Census())

	successor, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Target:   8,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.NoError(t, err)
	require.NoError(t, successor.Await(context.Background()))
	<-successor.Released()
}

func TestAuthorityFuseWinsLateCompletionAndRedactsDiagnostics(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority := newTestAuthority(t, 20*time.Millisecond, 10*time.Millisecond, diagnostics)
	identity := testIdentity(
		jobmgr.ProcessAttemptStore,
		"raw-config-sensitive-fingerprint",
		"vault/main",
	)
	release := make(chan struct{})
	fenced := false
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Target:   11,
		OnContainment: func(error) {
			fenced = true
		},
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			<-release
			return errors.New("provider-sensitive-detail")
		},
	})
	require.NoError(t, err)

	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptDeadline)
	require.True(t, fenced)
	require.Equal(t, Census{Active: 1, Contained: 1}, authority.Census())
	require.Equal(t, attemptStateContained, attempt.stateSnapshot())

	close(release)
	<-attempt.Released()
	require.Equal(t, Census{}, authority.Census())
	require.Equal(t, attemptStateReleased, attempt.stateSnapshot())

	wire := diagnostics.String()
	require.Contains(t, wire, "vault/main")
	require.NotContains(t, wire, identity.Key)
	require.NotContains(t, wire, "provider-sensitive-detail")
}

func TestAuthorityAdmissionStopsFuseButTargetCutStillContainsLifetime(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority := newTestAuthority(t, 20*time.Millisecond, 10*time.Millisecond, diagnostics)
	entered := make(chan struct{})
	release := make(chan struct{})
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJob, "module/job", "module/job"),
		Target:   23,
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			close(entered)
			<-release
			return nil
		},
	})
	require.NoError(t, err)
	<-entered
	require.NoError(t, attempt.Admit())

	time.Sleep(40 * time.Millisecond)
	require.Equal(t, Census{Active: 1, Admitted: 1}, authority.Census())
	require.EqualValues(t, 1, authority.CutTarget(23))
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptRetired)
	require.Equal(t, Census{Active: 1, Contained: 1}, authority.Census())
	events := diagnostics.Snapshot()

	close(release)
	<-attempt.Released()
	require.Equal(t, Census{}, authority.Census())
	require.Len(t, events, 1)
	require.Equal(t, jobmgr.DiagnosticInfo, events[0].Level)
	require.ErrorIs(t, events[0].Err, jobmgr.ErrProcessAttemptRetired)
}

func TestAuthorityTargetCutPermanentlyRejectsRetiredTargets(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)

	require.Zero(t, authority.CutTarget(23))
	for _, target := range []uint64{22, 23} {
		_, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
			Identity: testIdentity(
				jobmgr.ProcessAttemptJob,
				fmt.Sprintf("module/job-%d", target),
				fmt.Sprintf("module/job-%d", target),
			),
			Target: target,
			Work:   func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
		})
		require.ErrorIs(t, err, jobmgr.ErrProcessAttemptRetired)
	}

	successor, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJob, "module/successor", "module/successor"),
		Target:   24,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.NoError(t, err)
	require.NoError(t, successor.Await(context.Background()))
	<-successor.Released()
}

func TestAuthorityCallerCancellationPrecedesUnobservedCompletion(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)

	for index := range 200 {
		attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
			Identity: testIdentity(
				jobmgr.ProcessAttemptFunctionInvocation,
				fmt.Sprintf("function-%d", index),
				fmt.Sprintf("function-%d", index),
			),
			Target: 1,
			Work:   func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
		})
		require.NoError(t, err)
		<-attempt.Released()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, attempt.Await(ctx), context.Canceled)
	}
}

func TestAuthorityCompletionAndCutHaveOneTerminalOwner(t *testing.T) {
	for range 200 {
		authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
			Identity: testIdentity(jobmgr.ProcessAttemptJobTest, "module/job/config", "module/job"),
			Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
				close(entered)
				<-release
				return nil
			},
		})
		require.NoError(t, err)
		<-entered

		cut := make(chan bool, 1)
		go func() {
			cut <- attempt.Cut(jobmgr.ErrProcessAttemptSuperseded)
		}()
		close(release)

		err = attempt.Await(context.Background())
		cutWon := <-cut
		switch {
		case err == nil:
			require.False(t, cutWon)
		case errors.Is(err, jobmgr.ErrProcessAttemptSuperseded):
			require.True(t, cutWon)
		default:
			require.NoError(t, err)
		}
		<-attempt.Released()
		require.Equal(t, Census{}, authority.Census())
	}
}

func TestAuthorityContainsPanicsWithoutPublishingPanicValues(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, diagnostics)
	identity := testIdentity(jobmgr.ProcessAttemptFunctionPoll, "module/job", "module/job")
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			panic("provider-sensitive-panic")
		},
	})
	require.NoError(t, err)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptQuarantined)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptWorkerPanic)
	<-attempt.Released()
	require.Equal(t, Census{Quarantined: 1}, authority.Census())
	_, err = authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptQuarantined)
	require.NotContains(t, diagnostics.String(), "provider-sensitive-panic")
}

func TestAuthorityContainsContainmentFencePanics(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority, err := newAuthority(diagnostics, policy{
		fuse:              time.Second,
		supersessionGrace: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWork := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseWork()
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptFunctionPoll, "module/job", "module/job"),
		OnContainment: func(error) {
			panic("provider-sensitive-fence-panic")
		},
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			<-release
			return nil
		},
	})
	require.NoError(t, err)

	var cut bool
	require.NotPanics(t, func() {
		cut = attempt.Cut(jobmgr.ErrProcessAttemptRetired)
	})
	require.True(t, cut)
	require.Equal(t, Census{Active: 1, Contained: 1}, authority.Census())
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptRetired)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptFencePanic)
	events := diagnostics.Snapshot()
	require.Len(t, events, 1)
	require.Equal(t, jobmgr.DiagnosticError, events[0].Level)

	releaseWork()
	<-attempt.Released()
	require.Equal(t, Census{Quarantined: 1}, authority.Census())
	require.Contains(t, diagnostics.String(), jobmgr.ErrProcessAttemptFencePanic.Error())
	require.NotContains(t, diagnostics.String(), "provider-sensitive-fence-panic")
}

func TestAuthorityReportsAttemptStuckAfterStopGrace(t *testing.T) {
	const grace = 10 * time.Second
	type event struct {
		Name  string
		Level jobmgr.DiagnosticLevel
	}
	contained := func(level jobmgr.DiagnosticLevel) event { return event{"job manager attempt contained", level} }
	stuck := event{"job manager contained attempt is stuck", jobmgr.DiagnosticError}
	released := event{"job manager contained attempt released", jobmgr.DiagnosticInfo}

	for name, test := range map[string]struct {
		grace   time.Duration
		cause   error
		stops   time.Duration
		blocked bool
		stuck   int
		events  []event
	}{
		"caller cancels, worker stops in time": {
			grace: grace, cause: context.Canceled, stops: grace - time.Second,
			events: []event{contained(jobmgr.DiagnosticInfo), released},
		},
		"caller times out, worker stops in time": {
			grace: grace, cause: context.DeadlineExceeded, stops: grace - time.Second,
			events: []event{contained(jobmgr.DiagnosticInfo), released},
		},
		"caller cancels, worker stops late": {
			grace: grace, cause: context.Canceled, stops: 10 * grace, stuck: 1,
			events: []event{contained(jobmgr.DiagnosticInfo), stuck, released},
		},
		"worker stops late, owner is blocked already": {
			grace: grace, cause: context.Canceled, stops: 10 * grace, blocked: true, stuck: 1,
			events: []event{
				contained(jobmgr.DiagnosticInfo),
				{"job manager contained attempt is stuck", jobmgr.DiagnosticInfo},
				released,
			},
		},
		"fuse expires, worker stops in time": {
			grace: grace, cause: jobmgr.ErrProcessAttemptDeadline, stops: grace - time.Second,
			events: []event{contained(jobmgr.DiagnosticError), released},
		},
		"no grace": {
			cause: context.Canceled, stops: 10 * grace,
			events: []event{contained(jobmgr.DiagnosticError), released},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				diagnostics := &recordingAttemptDiagnostics{}
				authority := newTestAuthority(t, time.Hour, time.Second, diagnostics)
				var calls atomic.Int32
				plan := jobmgr.ProcessAttemptPlan{
					Identity:  testIdentity(jobmgr.ProcessAttemptFunctionInvocation, "module/job", "module/job"),
					StopGrace: test.grace,
					Work: func(ctx context.Context, _ jobmgr.ProcessAttemptAdmission) error {
						<-ctx.Done()
						time.Sleep(test.stops)
						return nil
					},
				}
				if test.grace != 0 {
					plan.OnStuck = func() bool {
						calls.Add(1)
						return !test.blocked
					}
				}
				attempt, err := authority.start(t.Context(), plan)
				require.NoError(t, err)
				require.True(t, attempt.Cut(test.cause))
				<-attempt.Released()
				synctest.Wait()

				require.EqualValues(t, test.stuck, calls.Load())
				var events []event
				for _, e := range diagnostics.Snapshot() {
					events = append(events, event{e.Name, e.Level})
				}
				require.Equal(t, test.events, events)
				require.Equal(t, Census{}, authority.Census())
			})
		})
	}
}

func TestAuthorityContainsStuckCallbackPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		diagnostics := &recordingAttemptDiagnostics{}
		authority := newTestAuthority(t, time.Hour, time.Second, diagnostics)
		release := make(chan struct{})
		attempt, err := authority.start(t.Context(), jobmgr.ProcessAttemptPlan{
			Identity:  testIdentity(jobmgr.ProcessAttemptFunctionInvocation, "module/job", "module/job"),
			StopGrace: time.Second,
			OnStuck:   func() bool { panic("provider-sensitive-stuck-panic") },
			Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
				<-release
				return nil
			},
		})
		require.NoError(t, err)
		require.True(t, attempt.Cut(context.Canceled))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Contains(t, diagnostics.String(), jobmgr.ErrProcessAttemptFencePanic.Error())
		require.NotContains(t, diagnostics.String(), "provider-sensitive-stuck-panic")

		close(release)
		<-attempt.Released()
		require.Equal(t, Census{Quarantined: 1}, authority.Census())
	})
}

func TestAuthorityRejectsStuckCallbackWithoutStopGrace(t *testing.T) {
	authority := newTestAuthority(t, time.Second, time.Second, nil)
	_, err := authority.start(t.Context(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptFunctionInvocation, "module/job", "module/job"),
		OnStuck:  func() bool { return true },
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorContains(t, err, "invalid attempt plan")
}

func TestAuthorityContainmentFenceReceivesRawCause(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
	release := make(chan struct{})
	fenced := make(chan error, 1)
	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJobRuntime, "module/job", "module/job"),
		Target:   23,
		OnContainment: func(cause error) {
			fenced <- cause
		},
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			<-release
			return nil
		},
	})
	require.NoError(t, err)

	independent := errors.New("independent failure")
	cause := errors.Join(jobmgr.ErrProcessAttemptRetired, independent)
	require.True(t, attempt.Cut(cause))
	require.Equal(t, cause, <-fenced)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptRetired)
	require.ErrorIs(t, attempt.Await(context.Background()), independent)

	close(release)
	<-attempt.Released()
}

func TestAuthorityOrdinaryPreAdmissionErrorDoesNotQuarantine(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
	identity := testIdentity(jobmgr.ProcessAttemptJob, "module/job", "module/job")
	rejected := errors.New("candidate rejected")

	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			return rejected
		},
	})
	require.NoError(t, err)
	require.ErrorIs(t, attempt.Await(context.Background()), rejected)
	<-attempt.Released()
	require.Equal(t, Census{}, authority.Census())

	successor, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.NoError(t, err)
	require.NoError(t, successor.Await(context.Background()))
	<-successor.Released()
}

func TestAuthorityRetainedPreAdmissionErrorQuarantinesOnlyIdentity(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
	identity := testIdentity(jobmgr.ProcessAttemptJob, "module/job", "module/job")
	retained := lifecycle.RetainOwnership(errors.New("candidate cleanup failed"))

	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
			return retained
		},
	})
	require.NoError(t, err)
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptQuarantined)
	require.False(t, lifecycle.OwnershipRetained(attempt.Await(context.Background())))
	<-attempt.Released()
	require.Equal(t, Census{Quarantined: 1}, authority.Census())

	_, err = authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptQuarantined)

	other, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJob, "module/other", "module/other"),
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.NoError(t, err)
	require.NoError(t, other.Await(context.Background()))
	<-other.Released()
	require.Equal(t, Census{Quarantined: 1}, authority.Census())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, authority.Shutdown(ctx))
}

func TestAuthorityAdmittedTerminalErrorQuarantinesBeforeRelease(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, diagnostics)
	identity := testIdentity(jobmgr.ProcessAttemptJobRuntime, "module/job", "module/job")
	admitted := make(chan error, 1)
	release := make(chan struct{})

	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work: func(_ context.Context, admission jobmgr.ProcessAttemptAdmission) error {
			admitted <- admission.Admit()
			<-release
			return errors.New("provider-sensitive-cleanup")
		},
	})
	require.NoError(t, err)
	require.NoError(t, <-admitted)
	require.Equal(t, Census{Active: 1, Admitted: 1}, authority.Census())

	close(release)
	<-attempt.Released()
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptQuarantined)
	require.Equal(t, Census{Quarantined: 1}, authority.Census())

	_, err = authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptQuarantined)
	require.NotContains(t, diagnostics.String(), "provider-sensitive-cleanup")
}

func TestAuthorityAdmissionAfterCutReturnsTerminalDisposition(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
	entered := make(chan struct{})
	proceed := make(chan struct{})
	admitted := make(chan error, 1)

	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: testIdentity(jobmgr.ProcessAttemptJobRuntime, "module/job", "module/job"),
		Work: func(_ context.Context, admission jobmgr.ProcessAttemptAdmission) error {
			close(entered)
			<-proceed
			err := admission.Admit()
			admitted <- err
			return err
		},
	})
	require.NoError(t, err)
	<-entered
	require.True(t, attempt.Cut(jobmgr.ErrProcessAttemptRetired))
	close(proceed)

	require.ErrorIs(t, <-admitted, jobmgr.ErrProcessAttemptRetired)
	<-attempt.Released()
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptRetired)
}

func TestAuthorityContainedAdmittedTerminalErrorQuarantinesOnRelease(t *testing.T) {
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, nil)
	identity := testIdentity(jobmgr.ProcessAttemptFunctionBundle, "module/agent", "module")
	admitted := make(chan error, 1)
	release := make(chan struct{})

	attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work: func(_ context.Context, admission jobmgr.ProcessAttemptAdmission) error {
			admitted <- admission.Admit()
			<-release
			return errors.New("cleanup failed")
		},
	})
	require.NoError(t, err)
	require.NoError(t, <-admitted)
	require.True(t, attempt.Cut(jobmgr.ErrProcessAttemptRetired))
	require.ErrorIs(t, attempt.Await(context.Background()), jobmgr.ErrProcessAttemptRetired)
	close(release)
	<-attempt.Released()
	require.Equal(t, Census{Quarantined: 1}, authority.Census())

	_, err = authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
		Identity: identity,
		Work:     func(context.Context, jobmgr.ProcessAttemptAdmission) error { return nil },
	})
	require.ErrorIs(t, err, jobmgr.ErrProcessAttemptQuarantined)
}

// The process stop cuts every attempt, so the cut itself is no error. A worker that does not stop is one.
func TestAuthorityShutdownReportsOnlyRetainedAttempts(t *testing.T) {
	type event struct {
		After    time.Duration
		Name     string
		Level    jobmgr.DiagnosticLevel
		Resource string
	}
	contained := func(resource string) event {
		return event{0, "job manager attempt contained", jobmgr.DiagnosticInfo, resource}
	}
	released := func(after time.Duration, resource string) event {
		return event{after, "job manager contained attempt released", jobmgr.DiagnosticInfo, resource}
	}
	retained := func(after time.Duration, resources ...string) []event {
		events := []event{{after, "job manager process retained attempts", jobmgr.DiagnosticError, ""}}
		for _, resource := range resources {
			events = append(
				events,
				event{after, "job manager process retained attempt", jobmgr.DiagnosticError, resource},
			)
		}
		return events
	}
	const quick, inTime, late = time.Millisecond, ShutdownGrace - time.Second, ShutdownGrace + time.Second

	for name, test := range map[string]struct {
		stops  map[string]time.Duration
		cut    bool
		budget time.Duration
		err    error
		events []event
	}{
		"no workers": {budget: time.Minute},
		"workers stop in time": {
			stops: map[string]time.Duration{"a": quick, "b": inTime}, budget: time.Minute,
			events: []event{contained("a"), contained("b"), released(quick, "a"), released(inTime, "b")},
		},
		"one worker stops late": {
			stops: map[string]time.Duration{"a": quick, "b": late}, budget: time.Minute,
			events: slices.Concat(
				[]event{contained("a"), contained("b"), released(quick, "a")},
				retained(ShutdownGrace, "b"),
				[]event{released(late, "b")},
			),
		},
		"worker cut before the stop does not stop": {
			stops: map[string]time.Duration{"a": late}, cut: true, budget: time.Minute,
			events: slices.Concat(
				[]event{contained("a")},
				retained(ShutdownGrace, "a"),
				[]event{released(late, "a")},
			),
		},
		"budget ends before the grace": {
			stops: map[string]time.Duration{"a": late}, budget: time.Second, err: context.DeadlineExceeded,
			events: slices.Concat(
				[]event{contained("a")},
				retained(time.Second, "a"),
				[]event{released(late, "a")},
			),
		},
		"budget ends after the grace": {
			stops: map[string]time.Duration{"a": 2 * late}, budget: late, err: context.DeadlineExceeded,
			events: slices.Concat(
				[]event{contained("a")},
				retained(ShutdownGrace, "a"),
				[]event{released(2*late, "a")},
			),
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				diagnostics := &recordingAttemptDiagnostics{}
				authority := newTestAuthority(t, time.Hour, time.Second, diagnostics)
				for _, resource := range slices.Sorted(maps.Keys(test.stops)) {
					_, err := authority.start(t.Context(), jobmgr.ProcessAttemptPlan{
						Identity: testIdentity(jobmgr.ProcessAttemptJobRuntime, resource, resource),
						Target:   1,
						Work: func(ctx context.Context, admission jobmgr.ProcessAttemptAdmission) error {
							if err := admission.Admit(); err != nil {
								return err
							}
							<-ctx.Done()
							time.Sleep(test.stops[resource])
							return nil
						},
					})
					require.NoError(t, err)
				}
				synctest.Wait()
				start := time.Now()
				if test.cut {
					authority.CutTarget(1)
				}

				ctx, cancel := context.WithTimeout(t.Context(), test.budget)
				defer cancel()
				require.ErrorIs(t, authority.Shutdown(ctx), test.err)
				time.Sleep(time.Minute)
				synctest.Wait()

				var events []event
				for i, e := range diagnostics.Snapshot() {
					events = append(events, event{diagnostics.at(i).Sub(start), e.Name, e.Level, e.Resource})
				}
				require.Equal(t, test.events, events)
				require.Equal(t, Census{}, authority.Census())
			})
		})
	}
}

// The plugin exits after the shutdown, so an event recorded later would be missing from its log.
func TestAuthorityShutdownWaitsForItsEvents(t *testing.T) {
	const contained, released = "job manager attempt contained", "job manager contained attempt released"
	const panicked, quarantined = "job manager attempt worker panicked", "job manager attempt identity quarantined"
	stop := func() error { return nil }
	fail := func() error { return errors.New("cleanup failed") }

	for name, test := range map[string]struct {
		held   string
		early  bool // the caller cuts the attempt before the shutdown
		finish func() error
		events []string
	}{
		"release": {
			held: released, finish: stop, events: []string{contained, released},
		},
		"release that began before the shutdown": {
			held: released, early: true, finish: stop, events: []string{contained, released},
		},
		"cut by a caller": {
			held: contained, early: true, finish: stop, events: []string{released, contained},
		},
		"worker panic": {
			held: panicked, finish: func() error { panic("worker") },
			events: []string{contained, panicked, released, quarantined},
		},
		"quarantine": {
			held: quarantined, finish: fail, events: []string{contained, released, quarantined},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				diagnostics := &holdingAttemptDiagnostics{hold: test.held, release: make(chan struct{})}
				authority := newTestAuthority(t, time.Hour, time.Second, diagnostics)
				running, err := authority.start(t.Context(), jobmgr.ProcessAttemptPlan{
					Identity: testIdentity(jobmgr.ProcessAttemptJobRuntime, "job", "job"),
					Work: func(ctx context.Context, admission jobmgr.ProcessAttemptAdmission) error {
						if err := admission.Admit(); err != nil {
							return err
						}
						<-ctx.Done()
						return test.finish()
					},
				})
				require.NoError(t, err)
				synctest.Wait()
				if test.early {
					go running.Cut(context.Canceled)
					synctest.Wait()
				}

				done := make(chan error, 1)
				go func() { done <- authority.Shutdown(t.Context()) }()
				synctest.Wait()
				require.Zero(t, authority.Census().Active)
				returned := len(done) != 0
				close(diagnostics.release)
				require.NoError(t, <-done)
				require.False(t, returned, "shutdown returned before the event was recorded")
				var events []string
				for _, event := range diagnostics.Snapshot() {
					events = append(events, event.Name)
				}
				// The cut and the worker log from two goroutines, so their events have no fixed order.
				require.ElementsMatch(t, test.events, events)
			})
		})
	}
}

func TestAuthorityShutdownReportsBoundedRetainedSample(t *testing.T) {
	diagnostics := &recordingAttemptDiagnostics{}
	authority := newTestAuthority(t, time.Second, 10*time.Millisecond, diagnostics)
	releases := make([]chan struct{}, 0, 12)
	attempts := make([]*attempt, 0, 12)
	for index := range 12 {
		release := make(chan struct{})
		releases = append(releases, release)
		attempt, err := authority.start(context.Background(), jobmgr.ProcessAttemptPlan{
			Identity: testIdentity(
				jobmgr.ProcessAttemptFunctionInvocation,
				fmt.Sprintf("private-%d", index),
				fmt.Sprintf("module/job/%d", index),
			),
			Work: func(context.Context, jobmgr.ProcessAttemptAdmission) error {
				<-release
				return nil
			},
		})
		require.NoError(t, err)
		attempts = append(attempts, attempt)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, authority.Shutdown(ctx), context.DeadlineExceeded)
	require.Equal(t, Census{Active: 12, Contained: 12}, authority.Census())

	events := diagnostics.Snapshot()
	var aggregate *jobmgr.DiagnosticEvent
	samples := 0
	for index := range events {
		switch events[index].Name {
		case "job manager process retained attempts":
			event := events[index]
			aggregate = &event
		case "job manager process retained attempt":
			samples++
		}
	}
	require.NotNil(t, aggregate)
	require.EqualValues(t, 12, aggregate.Count)
	require.Equal(t, MaximumDiagnosticIdentitySample, samples)

	for _, release := range releases {
		close(release)
	}
	for _, attempt := range attempts {
		<-attempt.Released()
	}
	require.Equal(t, Census{}, authority.Census())
}

func TestAuthorityProductionPolicyIsFixed(t *testing.T) {
	require.Equal(t, 2*time.Minute, DefaultFuse)
	require.Equal(t, 2*time.Second, DefaultSupersessionGrace)
	require.Equal(t, 2*time.Second, ShutdownGrace)
}

func newTestAuthority(
	t *testing.T,
	fuse time.Duration,
	grace time.Duration,
	diagnostics jobmgr.DiagnosticObserver,
) *Authority {
	t.Helper()
	authority, err := newAuthority(diagnostics, policy{
		fuse:              fuse,
		supersessionGrace: grace,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, authority.Shutdown(ctx))
	})
	return authority
}

func testIdentity(
	namespace jobmgr.ProcessAttemptNamespace,
	key, resource string,
) jobmgr.ProcessAttemptIdentity {
	return jobmgr.ProcessAttemptIdentity{
		Namespace: namespace,
		Key:       key,
		Resource:  resource,
	}
}

// holdingAttemptDiagnostics records the event named hold only after release.
type holdingAttemptDiagnostics struct {
	recordingAttemptDiagnostics
	hold    string
	release chan struct{}
}

func (had *holdingAttemptDiagnostics) ObserveDiagnostic(event jobmgr.DiagnosticEvent) {
	if event.Name == had.hold {
		<-had.release
	}
	had.recordingAttemptDiagnostics.ObserveDiagnostic(event)
}

type recordingAttemptDiagnostics struct {
	mu     sync.Mutex
	events []jobmgr.DiagnosticEvent
	times  []time.Time
}

func (rad *recordingAttemptDiagnostics) ObserveDiagnostic(event jobmgr.DiagnosticEvent) {
	rad.mu.Lock()
	rad.events = append(rad.events, event)
	rad.times = append(rad.times, time.Now())
	rad.mu.Unlock()
}

// at returns when the event with this index was observed.
func (rad *recordingAttemptDiagnostics) at(index int) time.Time {
	rad.mu.Lock()
	defer rad.mu.Unlock()
	return rad.times[index]
}

func (rad *recordingAttemptDiagnostics) Snapshot() []jobmgr.DiagnosticEvent {
	rad.mu.Lock()
	defer rad.mu.Unlock()
	return append([]jobmgr.DiagnosticEvent(nil), rad.events...)
}

func (rad *recordingAttemptDiagnostics) String() string {
	events := rad.Snapshot()
	var builder strings.Builder
	for _, event := range events {
		fmt.Fprintf(
			&builder,
			"%s %s %s %v %d\n",
			event.Name,
			event.Resource,
			event.State,
			event.Err,
			event.Count,
		)
	}
	return builder.String()
}
