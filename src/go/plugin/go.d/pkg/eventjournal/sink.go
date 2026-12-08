// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
)

const streamLockName = "eventjournal"

// sdkSink writes one stream through the journal SDK. The worker owns append,
// sync and retention. Writer.Close joins the worker before closing the sink.
type sdkSink struct {
	log                 *sdkjournal.Log
	lease               *filelock.Locker
	checkRetention      bool // set synchronously by the SDK lifecycle observer
	host                Host
	uniqueOwnerRealtime bool
	minRealtimeUsec     uint64
	observedAge         *observedAgeRetention
	binaryEncodedFields atomic.Uint64
}

func openSDKSink(
	ctx context.Context,
	dir, source string,
	policy Policy,
	scope RetentionScope,
	host Host,
	uniqueOwnerRealtime bool,
) (_ *sdkSink, openErr error) {
	if host == nil {
		return nil, errors.New("missing journal host provider")
	}

	if scope != OwnerRetention && scope != MachineRetention {
		return nil, fmt.Errorf("eventjournal: invalid retention scope %d", scope)
	}
	if uniqueOwnerRealtime && scope != OwnerRetention {
		return nil, errors.New("eventjournal: unique owner realtime requires owner retention")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create journal stream directory %s: %w", dir, err)
	}
	lease := filelock.New(dir)
	locked, err := lease.Lock(streamLockName)
	if err != nil {
		return nil, fmt.Errorf("lock journal stream %s: %w", dir, err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s", ErrStreamBusy, dir)
	}
	opened := false
	defer func() {
		if !opened {
			if err := lease.Unlock(streamLockName); err != nil {
				openErr = errors.Join(openErr, fmt.Errorf("release journal stream %s: %w", dir, err))
			}
		}
	}()

	ownerRetention := scope == OwnerRetention
	sink := &sdkSink{lease: lease, host: host, uniqueOwnerRealtime: uniqueOwnerRealtime}
	if ownerRetention {
		inventory, err := inspectRecoveredStream(ctx, dir, source)
		if err != nil {
			return nil, err
		}
		if uniqueOwnerRealtime {
			// The SDK resumes one machine's clock. A restored machine ID can
			// resume an older chain, so seed the first append from the owner.
			sink.minRealtimeUsec = 1
			for _, file := range inventory.Files {
				if file.Entries > 0 {
					sink.minRealtimeUsec = max(sink.minRealtimeUsec, file.TailRealtime+1)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	logCfg := sdkjournal.LogConfig{
		Source:              source,
		StrictSystemdNaming: ownerRetention,
		RootRetention:       ownerRetention,
		Options: sdkjournal.Options{
			MachineID:   host.MachineID(),
			BootID:      host.BootID(),
			Compact:     true,
			Compression: sdkjournal.CompressionNone,
			Seal:        nil,
		},
		RotationPolicy:  rotationPolicy(policy),
		RetentionPolicy: retentionPolicy(policy),
		OpenMode:        sdkjournal.LogOpenEager,
		IdentityMode:    sdkjournal.LogIdentityStrict,
	}

	if ownerRetention {
		logCfg.Lifecycle = sdkjournal.LogLifecycleObserverFunc(sink.observeLifecycle)
	}
	if uniqueOwnerRealtime && policy.MaxDuration > 0 {
		sink.observedAge = newObservedAgeRetention(policy)
		// Let the SDK handle regular rotations and size retention. An owner
		// cursor can run ahead of the clock, so age uses observations.
		logCfg.RetentionPolicy.MaxAge = nil
		logCfg.RotationPolicy = logCfg.RotationPolicy.WithMaxDuration(time.Duration(sink.observedAge.rotation) * time.Microsecond)
	}
	log, err := sdkjournal.NewLog(dir, logCfg)
	if err != nil {
		return nil, fmt.Errorf("open journal log %s: %w", dir, err)
	}

	sink.log = log
	if ownerRetention {
		sink.checkRetention = true
		if err := sink.implicitRetentionError(); err != nil {
			return nil, errors.Join(err, log.CloseWithoutRetention())
		}
	}
	if sink.observedAge != nil {
		sink.observedAge.logConfig = logCfg
		if err := sink.maintainObservedAge(time.Now()); err != nil {
			return nil, errors.Join(err, sink.log.CloseWithoutRetention())
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, sink.log.CloseWithoutRetention())
	}

	opened = true
	return sink, nil
}

func (s *sdkSink) inspectRetention() (sdkjournal.RootRetentionInventory, error) {
	return s.log.InspectRootRetention()
}

// The SDK runs implicit owner retention after these transitions. Polling its
// result on every append would copy the previous inventory, even between sweeps.
func (s *sdkSink) observeLifecycle(event sdkjournal.LogLifecycleEvent) {
	switch event.Type {
	case sdkjournal.LogLifecycleCreated, sdkjournal.LogLifecycleRotated, sdkjournal.LogLifecycleArchived:
		s.checkRetention = true
	}
	if s.observedAge != nil && (event.Type == sdkjournal.LogLifecycleCreated || event.Type == sdkjournal.LogLifecycleRotated) {
		s.observedAge.active = observedRange{}
	}
}

func (s *sdkSink) implicitRetentionError() error {
	if !s.checkRetention {
		return nil
	}
	s.checkRetention = false
	if result, ok := s.log.LastRootRetentionResult(); ok && result.Err != nil {
		return fmt.Errorf("enforce journal retention: %w", result.Err)
	}
	return nil
}

func inspectRecoveredStream(ctx context.Context, dir, source string) (sdkjournal.RootRetentionInventory, error) {
	inventory, err := sdkjournal.InspectRootRetention(dir, source)
	if err != nil {
		return sdkjournal.RootRetentionInventory{}, fmt.Errorf("inspect journal stream %s: %w", dir, err)
	}
	for _, file := range inventory.Files {
		if file.Active {
			if err := sdkjournal.VerifyIndex(ctx, file.Path); err != nil {
				return sdkjournal.RootRetentionInventory{}, fmt.Errorf("verify recovered journal %s: %w", file.Path, err)
			}
		}
	}
	return inventory, nil
}

func rotationPolicy(p Policy) sdkjournal.RotationPolicy {
	policy := sdkjournal.RotationPolicy{}
	if p.RotationSize > 0 {
		policy = policy.WithMaxFileSize(p.RotationSize)
	}
	if p.RotationDuration > 0 {
		policy = policy.WithMaxDuration(p.RotationDuration)
	}
	return policy
}

func retentionPolicy(p Policy) sdkjournal.RetentionPolicy {
	policy := sdkjournal.RetentionPolicy{}
	if p.MaxSize > 0 {
		policy = policy.WithMaxBytes(p.MaxSize)
	}
	if p.MaxDuration > 0 {
		policy = policy.WithMaxAge(p.MaxDuration)
	}
	return policy
}

func (s *sdkSink) writeRaw(payloads [][]byte, binaryFields int, realtimeUsec, monotonicUsec int64) error {
	if realtimeUsec < 0 || monotonicUsec < 0 {
		return errNegativeTimestamp
	}
	observedUsec := uint64(realtimeUsec)
	realtime := max(observedUsec, s.minRealtimeUsec)
	if r := s.observedAge; r != nil && r.needsObservedRotation(observedUsec, realtime) {
		if err := s.reopenAfterArchiving(); err != nil {
			return err
		}
	}

	err := s.log.AppendRaw(payloads, sdkjournal.EntryOptions{
		RealtimeUsec:     realtime,
		RealtimeUsecSet:  true,
		MonotonicUsec:    uint64(monotonicUsec),
		MonotonicUsecSet: true,
		BootID:           s.host.BootID(),
	})
	if err == nil {
		if s.uniqueOwnerRealtime {
			s.minRealtimeUsec = realtime + 1
		}
		if r := s.observedAge; r != nil {
			if !r.active.valid {
				r.activeHead = realtime
			}
			r.active.add(observedUsec)
		}
		if binaryFields > 0 {
			s.binaryEncodedFields.Add(uint64(binaryFields))
		}
	}
	if retentionErr := s.implicitRetentionError(); retentionErr != nil {
		return errors.Join(err, retentionErr)
	}
	return err
}

func (s *sdkSink) binaryFieldCount() uint64 {
	return s.binaryEncodedFields.Load()
}

func (s *sdkSink) sweepRetention() error {
	if s.observedAge != nil {
		if err := s.maintainObservedAge(time.Now()); err != nil {
			return err
		}
	}
	err := s.log.EnforceRetention()
	s.checkRetention = false // Explicit retention already returns its result.
	return err
}

func (s *sdkSink) sync() error {
	return s.log.Sync()
}

func (s *sdkSink) close() error {
	dir, source := s.log.ConfiguredDirectory(), s.log.Source()
	err := s.log.Close()
	if retentionErr := s.implicitRetentionError(); retentionErr != nil {
		err = errors.Join(err, retentionErr)
	}
	if r := s.observedAge; r != nil {
		if err == nil {
			err = r.pruneClosed(dir, source, time.Now())
		}
		err = errors.Join(err, r.syncRemoved())
	}
	s.log = nil
	if releaseErr := s.lease.Unlock(streamLockName); releaseErr != nil {
		return errors.Join(err, fmt.Errorf("release journal stream: %w", releaseErr))
	}
	return err
}
