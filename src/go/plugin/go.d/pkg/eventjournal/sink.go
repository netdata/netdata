// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
)

const streamLockName = "eventjournal"

// sdkSink writes one stream through the journal SDK: eager open, strict identity, compact, uncompressed, unsealed.
type sdkSink struct {
	mu                  sync.Mutex
	log                 *sdkjournal.Log
	lease               *filelock.Locker
	checkRetention      bool // set synchronously by the SDK lifecycle observer
	host                Host
	binaryEncodedFields atomic.Uint64
}

func openSDKSink(
	ctx context.Context,
	dir, source string,
	policy Policy,
	scope RetentionScope,
	host Host,
) (_ *sdkSink, openErr error) {
	if host == nil {
		return nil, errors.New("missing journal host provider")
	}

	if scope != OwnerRetention && scope != MachineRetention {
		return nil, fmt.Errorf("eventjournal: invalid retention scope %d", scope)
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
	if ownerRetention {
		if err := verifyRecoveredActives(ctx, dir, source); err != nil {
			return nil, err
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

	sink := &sdkSink{lease: lease, host: host}
	if ownerRetention {
		logCfg.Lifecycle = sdkjournal.LogLifecycleObserverFunc(sink.observeLifecycle)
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

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, log.CloseWithoutRetention())
	}

	opened = true
	return sink, nil
}

// The SDK runs implicit owner retention after these transitions. Polling its
// result on every append would copy the previous inventory, even between sweeps.
func (s *sdkSink) observeLifecycle(event sdkjournal.LogLifecycleEvent) {
	switch event.Type {
	case sdkjournal.LogLifecycleCreated, sdkjournal.LogLifecycleRotated, sdkjournal.LogLifecycleArchived:
		s.checkRetention = true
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

func verifyRecoveredActives(ctx context.Context, dir, source string) error {
	inventory, err := sdkjournal.InspectRootRetention(dir, source)
	if err != nil {
		return fmt.Errorf("inspect journal stream %s: %w", dir, err)
	}
	for _, file := range inventory.Files {
		if file.Active {
			if err := sdkjournal.VerifyIndex(ctx, file.Path); err != nil {
				return fmt.Errorf("verify recovered journal %s: %w", file.Path, err)
			}
		}
	}
	return nil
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

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	err := s.log.AppendRaw(payloads, sdkjournal.EntryOptions{
		RealtimeUsec:     uint64(realtimeUsec),
		RealtimeUsecSet:  true,
		MonotonicUsec:    uint64(monotonicUsec),
		MonotonicUsecSet: true,
		BootID:           s.host.BootID(),
	})
	if err == nil && binaryFields > 0 {
		s.binaryEncodedFields.Add(uint64(binaryFields))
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
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	err := s.log.EnforceRetention()
	s.checkRetention = false // Explicit retention already returns its result.
	return err
}

func (s *sdkSink) sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	return s.log.Sync()
}

func (s *sdkSink) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return nil
	}
	err := s.log.Close()
	if retentionErr := s.implicitRetentionError(); retentionErr != nil {
		err = errors.Join(err, retentionErr)
	}
	s.log = nil
	if releaseErr := s.lease.Unlock(streamLockName); releaseErr != nil {
		return errors.Join(err, fmt.Errorf("release journal stream: %w", releaseErr))
	}
	return err
}
