// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
)

const (
	streamLockName = "eventjournal"
	streamLockFile = streamLockName + ".collector.lock" // filelock's on-disk name
)

func lockStream(dir string) (*filelock.Locker, error) {
	lease := filelock.New(dir)
	locked, err := lease.Lock(streamLockName)
	if err != nil {
		return nil, fmt.Errorf("lock journal stream %s: %w", dir, err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s", ErrStreamBusy, dir)
	}
	return lease, nil
}

var newSDKLog = sdkjournal.NewLog // replaced by tests that make the deletions of machine retention fail

// sdkSink writes one stream through the journal SDK. The worker owns append,
// sync and retention. Writer.Close joins the worker before closing the sink.
type sdkSink struct {
	log                 *sdkjournal.Log
	lease               *filelock.Locker
	onArchive           func() // confirms pending writes on the worker goroutine
	checkRetention      bool   // set synchronously by the SDK lifecycle observer
	syncActiveDirectory bool   // set on SDK creation or rotation until the directory barriers succeed
	host                Host
	ownerCursor         *ownerCursorState
	ownerMaxSize        uint64
	observedAge         *observedAgeRetention
	evictions           retentionEvictions
	inventoriedFiles    map[retentionFileKey]uint64
	inUse               *inUseFiles
	damaged             *damagedFiles
	binaryEncodedFields atomic.Uint64
}

// Resolve job limits only after acquiring the lease, before recovery or eviction.
type sinkOpen struct {
	mode          sdkjournal.LogOpenMode
	resolvePolicy func(dir string, policy Policy) (Policy, error)
	archiveCache  *archiveCache
}

func openSink(
	ctx context.Context,
	dir, source string,
	policy Policy,
	scope RetentionScope,
	host Host,
	uniqueOwnerRealtime bool,
	opts sinkOpen,
) (_ *sdkSink, openErr error) {
	if host == nil {
		return nil, errors.New("missing journal host provider")
	}
	if source == "" {
		source = "system" // Match the SDK default when identifying files during recovery.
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
	if opts.mode == sdkjournal.LogOpenLazy {
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("journal stream %s is not a directory", dir)
		}
	} else if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create journal stream directory %s: %w", dir, err)
	}
	lease, err := lockStream(dir)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			if err := lease.Unlock(streamLockName); err != nil {
				openErr = errors.Join(openErr, fmt.Errorf("release journal stream %s: %w", dir, err))
			}
		}
	}()

	if opts.resolvePolicy != nil {
		policy, err = opts.resolvePolicy(dir, policy)
		if err != nil {
			return nil, err
		}
	}
	ownerRetention := scope == OwnerRetention
	sink := &sdkSink{lease: lease, host: host, inUse: newInUseFiles(), damaged: newDamagedFiles(scope, policy)}
	if sink.inUse.refusesInUse {
		err := sink.inUse.find(dir, source, scope)
		if err == nil {
			err = sink.inUse.deleteSetAside()
		}
		if err != nil {
			return nil, fmt.Errorf("clean journal stream directory %s: %w", dir, err)
		}
	}
	if err := sink.damaged.find(dir, source); err != nil {
		return nil, fmt.Errorf("find damaged journal files in %s: %w", dir, err)
	}
	sink.damaged.expire(time.Now())

	var position chainPosition
	if ownerRetention {
		position, err = sink.recoverOwnerStream(ctx, dir, source, uniqueOwnerRealtime)
	} else {
		position, err = sink.recoverMachineStream(ctx, filepath.Join(dir, host.MachineID().String()), source, policy.MaxSize > 0)
	}
	if err != nil {
		return nil, err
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
		OpenMode:        opts.mode,
		IdentityMode:    sdkjournal.LogIdentityStrict,
	}

	if ownerRetention {
		logCfg.Lifecycle = sdkjournal.LogLifecycleObserverFunc(sink.observeLifecycle)
	} else {
		logCfg.Lifecycle = sdkjournal.LogLifecycleObserverFunc(sink.observeArchive)
	}
	if uniqueOwnerRealtime && policy.MaxSize > 0 {
		// Implicit SDK retention can delete the last file backing the cursor.
		// Invoke its byte pruning explicitly after securing the cursor floor.
		sink.ownerMaxSize = policy.MaxSize
		logCfg.RetentionPolicy.MaxBytes = nil
		if logCfg.RotationPolicy.MaxFileSize == nil {
			logCfg.RotationPolicy = logCfg.RotationPolicy.WithMaxFileSize(defaultRotationSize(policy.MaxSize))
		}
	}
	if uniqueOwnerRealtime && policy.MaxDuration > 0 {
		sink.observedAge = newObservedAgeRetention(policy, opts.archiveCache)
		// Let the SDK handle regular rotations and size retention. An owner
		// cursor can run ahead of the clock, so age uses observations.
		logCfg.RetentionPolicy.MaxAge = nil
		logCfg.RotationPolicy = logCfg.RotationPolicy.WithMaxDuration(time.Duration(sink.observedAge.rotation) * time.Microsecond)
	}
	openCfg := logCfg
	position.continueIn(&openCfg.Options) // logCfg also serves later rotations.
	log, err := newSDKLog(dir, openCfg)
	for sink.inUse.resolve(err) == refusalSetAside {
		log, err = newSDKLog(dir, openCfg)
	}
	if err != nil {
		return nil, fmt.Errorf("open journal log %s: %w", dir, err)
	}

	sink.log = log
	if ownerRetention {
		sink.checkRetention = true
		if err := sink.finishImplicitRetention(); err != nil {
			return nil, errors.Join(err, log.CloseWithoutRetention())
		}
	}
	if sink.observedAge != nil {
		sink.observedAge.logConfig = logCfg
		if err := sink.maintainObservedAge(time.Now()); err != nil {
			return nil, errors.Join(err, sink.log.CloseWithoutRetention())
		}
	}
	if err := sink.enforceOwnerSize(); err != nil {
		return nil, errors.Join(err, sink.log.CloseWithoutRetention())
	}

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, sink.log.CloseWithoutRetention())
	}

	opened = true
	return sink, nil
}

func (s *sdkSink) inspectRetention() (RetentionInventory, error) {
	root, err := s.log.InspectRootRetention()
	if err != nil {
		return RetentionInventory{}, err
	}
	inventory := RetentionInventory{RootRetentionInventory: root}
	if r := s.observedAge; r != nil {
		inventory.Observed = make(map[string]ObservedRange, len(root.Files))
		for _, file := range root.Files {
			if file.Entries == 0 {
				continue
			}
			bounds := r.active
			if !file.Active {
				archive, err := r.archiveRange(file)
				if err != nil {
					return RetentionInventory{}, err
				}
				bounds = archive.observedRange
			}
			if bounds.valid {
				inventory.Observed[file.Path] = bounds.ObservedRange
			}
		}
	}
	inventory.EvictedRows = s.evictions.rows
	inventory.EvictedThroughUsec = s.evictions.through
	if s.ownerCursor != nil {
		inventory.ContinuityLost = s.sampleContinuity(root.Files)
	}
	s.evictions = retentionEvictions{}
	return inventory, nil
}

// The SDK syncs the old file before reporting either event, even when
// creating the successor fails. The worker tracks only entries already
// appended to the file being archived.
func (s *sdkSink) observeArchive(event sdkjournal.LogLifecycleEvent) {
	if s.onArchive == nil {
		return
	}
	switch event.Type {
	case sdkjournal.LogLifecycleRotated, sdkjournal.LogLifecycleArchived:
		s.onArchive()
	}
}

// The SDK runs implicit owner retention after these transitions. Polling its
// result on every append would copy the previous inventory, even between sweeps.
func (s *sdkSink) observeLifecycle(event sdkjournal.LogLifecycleEvent) {
	s.observeArchive(event)
	switch event.Type {
	case sdkjournal.LogLifecycleCreated, sdkjournal.LogLifecycleRotated:
		s.checkRetention = true
		s.syncActiveDirectory = s.ownerCursor != nil
		if s.observedAge != nil {
			s.observedAge.active = observedRange{}
		}
	case sdkjournal.LogLifecycleArchived:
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

// finishImplicitRetention runs the retention pass again if a file in use interrupted the SDK's pass.
func (s *sdkSink) finishImplicitRetention() error {
	err := s.implicitRetentionError()
	if _, refused := s.inUse.refusedDeletion(err); !refused {
		return err
	}
	if err := s.enforceRetention(); err != nil {
		return fmt.Errorf("enforce journal retention: %w", err)
	}
	return nil
}

func (s *sdkSink) enforceRetention() error {
	_, err := s.inUse.enforce(s.log.EnforceRetention)
	s.checkRetention = false // Explicit retention already returns its result.
	return err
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

func (s *sdkSink) appendRaw(payloads [][]byte, binaryFields int, realtimeUsec, monotonicUsec int64) (bool, error) {
	if realtimeUsec < 0 || monotonicUsec < 0 {
		return false, errNegativeTimestamp
	}
	observedUsec := uint64(realtimeUsec)
	realtime := observedUsec
	if s.ownerCursor != nil {
		realtime = max(realtime, s.ownerCursor.latest+1)
	}
	if r := s.observedAge; r != nil && r.needsObservedRotation(observedUsec, realtime) {
		if err := s.reopenAfterArchiving(); err != nil {
			return false, err
		}
	}

	opts := sdkjournal.EntryOptions{
		RealtimeUsec:     realtime,
		RealtimeUsecSet:  true,
		MonotonicUsec:    uint64(monotonicUsec),
		MonotonicUsecSet: true,
		BootID:           s.host.BootID(),
	}
	err := s.log.AppendRaw(payloads, opts)
	if _, refused := s.inUse.refusedDeletion(err); refused {
		// Machine retention failed after the rotation and before the append. The SDK does not repeat it for this file.
		if err = s.enforceRetention(); err == nil {
			err = s.log.AppendRaw(payloads, opts)
		}
	}
	if err != nil {
		if retentionErr := s.finishImplicitRetention(); retentionErr != nil {
			err = errors.Join(err, retentionErr)
		}
		return false, err
	}
	if s.ownerCursor != nil {
		s.ownerCursor.latest = realtime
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
	return s.checkRetention, nil
}

func (s *sdkSink) maintainAfterAppend() error {
	if err := s.finishImplicitRetention(); err != nil {
		return err
	}
	return s.enforceOwnerSize()
}

func (s *sdkSink) binaryFieldCount() uint64 {
	return s.binaryEncodedFields.Load()
}

func (s *sdkSink) filesInUse() bool { return s.inUse.pending() }

func (s *sdkSink) sweepRetention() error {
	if err := s.inUse.sweep(time.Now()); err != nil {
		return err
	}
	s.damaged.expire(time.Now())
	if s.observedAge != nil {
		if err := s.maintainObservedAge(time.Now()); err != nil {
			return err
		}
	}
	if s.ownerMaxSize > 0 {
		return s.enforceOwnerSize()
	}
	return s.enforceRetention()
}

func (s *sdkSink) sync() error {
	if err := s.log.Sync(); err != nil {
		return err
	}
	if s.syncActiveDirectory {
		// Make new names durable before publishing the tail.
		for _, dir := range []string{s.log.JournalDirectory(), s.log.ConfiguredDirectory()} {
			if err := safefile.SyncDir(dir); err != nil {
				return fmt.Errorf("sync journal directory %s: %w", dir, err)
			}
		}
		s.syncActiveDirectory = false
	}
	if s.ownerCursor != nil {
		// An interrupted later append can make the entire header unreadable.
		// Confirm a cursor only once it survives loss of the backing file.
		return s.ownerCursor.checkpoint()
	}
	return nil
}

func (s *sdkSink) close() error {
	dir, source := s.log.ConfiguredDirectory(), s.log.Source()
	// The next open finishes a retention pass that a file in use interrupts here.
	err := s.closeLog()
	if s.inUse.resolve(err) != refusalOther {
		err = nil
	}
	if retentionErr := s.implicitRetentionError(); retentionErr != nil && s.inUse.resolve(retentionErr) == refusalOther {
		err = errors.Join(err, retentionErr)
	}
	if r := s.observedAge; r != nil {
		if err == nil {
			err = s.pruneClosed(dir, source, time.Now())
		}
		err = errors.Join(err, r.syncRemoved())
	}
	if setAsideErr := s.inUse.deleteSetAside(); setAsideErr != nil {
		err = errors.Join(err, setAsideErr)
	}
	s.log = nil
	if releaseErr := s.lease.Unlock(streamLockName); releaseErr != nil {
		return errors.Join(err, fmt.Errorf("release journal stream: %w", releaseErr))
	}
	return err
}
