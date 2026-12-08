// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

const sourceRealtimeField = "_SOURCE_REALTIME_TIMESTAMP"

type observedRange struct {
	ObservedRange
	valid bool
}

func (r *observedRange) add(usec uint64) {
	if !r.valid {
		*r = observedRange{ObservedRange: ObservedRange{EarliestUsec: usec, LatestUsec: usec}, valid: true}
		return
	}
	r.EarliestUsec = min(r.EarliestUsec, usec)
	r.LatestUsec = max(r.LatestUsec, usec)
}

type archivedObservedRange struct {
	headSeqnum, tailSeqnum, tailRealtime uint64
	observedRange
}

type observedAgeRetention struct {
	maxAge, rotation uint64 // usec
	logConfig        sdkjournal.LogConfig
	active           observedRange
	activeHead       uint64
	archives         map[string]archivedObservedRange
	archivedPath     string
	archivedRange    observedRange
	byteRanges       map[string]archivedObservedRange
	pendingSync      map[string]struct{}
}

func newObservedAgeRetention(p Policy) *observedAgeRetention {
	maxAge := uint64(max(1, p.MaxDuration.Microseconds()))
	rotation := uint64(p.RotationDuration.Microseconds())
	if p.RotationDuration <= 0 {
		// Match the normal SDK duration default of one twentieth of the age limit.
		const ageRotationDivisor = 20
		rotation = (maxAge + ageRotationDivisor - 1) / ageRotationDivisor
	}
	return &observedAgeRetention{
		maxAge:      maxAge,
		rotation:    max(1, rotation),
		pendingSync: make(map[string]struct{}),
	}
}

func (r *observedAgeRetention) needsObservedRotation(observed, realtime uint64) bool {
	if !r.active.valid || realtime-r.activeHead >= r.rotation {
		return false // The SDK handles normal time-based rotation.
	}
	return max(r.active.LatestUsec, observed)-min(r.active.EarliestUsec, observed) >= r.rotation
}

// Reopening preserves the SDK's archive and sequence handling. The sink keeps
// the stream lease and its cursor floor across these internal rotations.
func (s *sdkSink) reopenAfterArchiving() error {
	dir := s.log.ConfiguredDirectory()
	if err := s.log.CloseWithoutRetention(); err != nil {
		return err
	}
	cfg := s.observedAge.logConfig
	cfg.OpenMode = sdkjournal.LogOpenLazy
	log, err := sdkjournal.NewLog(dir, cfg)
	if err != nil {
		return fmt.Errorf("reopen journal log %s: %w", dir, err)
	}
	s.log = log
	s.observedAge.active = observedRange{}
	s.checkRetention = true
	return s.implicitRetentionError()
}

func (s *sdkSink) maintainObservedAge(now time.Time) error {
	archiveErr, err := s.pruneObservedAge(now)
	if err != nil || archiveErr == nil || s.ownerMaxSize == 0 {
		return errors.Join(archiveErr, err)
	}
	// Byte pruning uses journal headers and protects the cursor before
	// eviction. If an unreadable archive survives, age still fails.
	if err := s.enforceOwnerSize(); err != nil {
		return errors.Join(archiveErr, err)
	}
	archiveErr, err = s.pruneObservedAge(now)
	return errors.Join(archiveErr, err)
}

// The first error reports isolated archive index failures. The second reports
// inventory, active file, or removal failures that preclude a size retry.
func (s *sdkSink) pruneObservedAge(now time.Time) (archiveErr, err error) {
	r := s.observedAge
	inventory, err := s.log.InspectRootRetention()
	if err != nil {
		return nil, errors.Join(err, r.syncRemoved())
	}
	expiry, err := r.expiredFiles(inventory, now)
	if err != nil {
		return nil, errors.Join(err, r.syncRemoved())
	}
	if expiry.active {
		if err := s.reopenAfterArchiving(); err != nil {
			return expiry.archiveErr, errors.Join(err, r.syncRemoved())
		}
		// The SDK names the archive. Resample before selecting paths to unlink.
		return s.pruneObservedAge(now)
	}
	return expiry.archiveErr, s.removeAgeExpired(expiry.archives)
}

func (s *sdkSink) pruneClosed(dir, source string, now time.Time) error {
	inventory, err := sdkjournal.InspectRootRetention(dir, source)
	if err != nil {
		return err
	}
	expiry, err := s.observedAge.expiredFiles(inventory, now)
	if err != nil {
		return err
	}
	return errors.Join(expiry.archiveErr, s.removeAgeExpired(expiry.archives))
}

func (s *sdkSink) removeAgeExpired(files []ageExpiredArchive) (err error) {
	r := s.observedAge
	defer func() { err = errors.Join(err, r.syncRemoved()) }()
	if len(files) == 0 {
		return nil
	}
	if err := s.ownerCursor.checkpoint(); err != nil {
		return err
	}
	for _, file := range files {
		if err := os.Remove(file.path); err != nil {
			return fmt.Errorf("remove age-expired journal %s: %w", file.path, err)
		}
		s.evictions.add(file.rows, file.through)
		delete(r.byteRanges, file.path)
		r.pendingSync[filepath.Dir(file.path)] = struct{}{}
	}
	return nil
}

type observedAgeExpiry struct {
	archives   []ageExpiredArchive
	active     bool
	archiveErr error
}

type ageExpiredArchive struct {
	path          string
	rows, through uint64
}

func (r *observedAgeRetention) expiredFiles(inventory sdkjournal.RootRetentionInventory, now time.Time) (observedAgeExpiry, error) {
	var expiry observedAgeExpiry
	var archiveErrors []error
	archives := make(map[string]archivedObservedRange, len(r.archives))
	stamp := now.UnixMicro()
	canExpire := stamp >= 0 && uint64(stamp) >= r.maxAge
	var cutoff uint64
	if canExpire {
		cutoff = uint64(stamp) - r.maxAge
	}
	for _, file := range inventory.Files {
		if file.Entries == 0 {
			continue
		}
		switch {
		case file.Active:
			if !r.active.valid {
				bounds, err := readObservedRange(file.Path)
				if err != nil {
					return observedAgeExpiry{}, err
				}
				r.active = bounds
				r.activeHead = file.HeadRealtime
			}
			expiry.active = canExpire && r.active.LatestUsec <= cutoff
		case !canExpire:
			continue
		default:
			// Saved realtime is an upper bound on the source timestamp.
			// Files already old by that clock need no index I/O.
			if file.TailRealtime <= cutoff {
				through := file.TailRealtime
				if cached, ok := r.cachedArchiveRange(file); ok {
					through = cached.LatestUsec
				}
				expiry.archives = append(expiry.archives, ageExpiredArchive{file.Path, file.Entries, through})
				continue
			}
			bounds, err := r.archiveRange(file)
			if err != nil {
				archiveErrors = append(archiveErrors, err)
				continue
			}
			if bounds.LatestUsec <= cutoff {
				expiry.archives = append(expiry.archives, ageExpiredArchive{file.Path, file.Entries, bounds.LatestUsec})
			} else {
				archives[file.Path] = bounds
			}
		}
	}
	r.archives = archives
	if err := errors.Join(archiveErrors...); err != nil {
		expiry.archiveErr = fmt.Errorf("cannot establish journal archive age: %w", err)
	}
	return expiry, nil
}

// A sealed file's indexed observation range is immutable. Reuse it across
// inventory requests and age sweeps until the file leaves the inventory.
func (r *observedAgeRetention) archiveRange(file sdkjournal.RootRetentionFile) (archivedObservedRange, error) {
	if cached, ok := r.cachedArchiveRange(file); ok {
		return cached, nil
	}
	bounds, err := readObservedRange(file.Path)
	if err != nil {
		return archivedObservedRange{}, err
	}
	if r.archives == nil {
		r.archives = make(map[string]archivedObservedRange)
	}
	cached := archivedObservedRange{file.HeadSeqnum, file.TailSeqnum, file.TailRealtime, bounds}
	r.archives[file.Path] = cached
	delete(r.byteRanges, file.Path)
	return cached, nil
}

// Match the archive named by the lifecycle event to its sealed header. These
// ranges only supplement byte eviction evidence. Age and inventory still read
// the index and report unreadable archives.
func (r *observedAgeRetention) cacheRecentlyArchived(files []sdkjournal.RootRetentionFile) {
	if r.archivedPath == "" {
		return
	}
	for _, file := range files {
		if file.Path == r.archivedPath && !file.Active && file.Entries > 0 {
			if r.byteRanges == nil {
				r.byteRanges = make(map[string]archivedObservedRange)
			}
			r.byteRanges[file.Path] = archivedObservedRange{file.HeadSeqnum, file.TailSeqnum, file.TailRealtime, r.archivedRange}
			break
		}
	}
	r.archivedPath, r.archivedRange = "", observedRange{}
}

func (r *observedAgeRetention) cachedArchiveRange(file sdkjournal.RootRetentionFile) (archivedObservedRange, bool) {
	cached, ok := r.archives[file.Path]
	return cached, ok && cached.matches(file)
}

func (r archivedObservedRange) matches(file sdkjournal.RootRetentionFile) bool {
	return r.headSeqnum == file.HeadSeqnum && r.tailSeqnum == file.TailSeqnum && r.tailRealtime == file.TailRealtime
}

func readObservedRange(path string) (bounds observedRange, err error) {
	reader, err := sdkjournal.OpenFile(path)
	if err != nil {
		return bounds, fmt.Errorf("open journal for observed age %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	err = reader.VisitUnique(sourceRealtimeField, func(value []byte) error {
		usec, err := strconv.ParseUint(string(value), 10, 64)
		if err != nil {
			return errors.New("invalid source realtime")
		}
		bounds.add(usec)
		return nil
	})
	if err != nil {
		return bounds, fmt.Errorf("read journal observed age %s: %w", path, err)
	}
	if !bounds.valid {
		return bounds, fmt.Errorf("read journal observed age %s: missing source realtime", path)
	}
	return bounds, nil
}

func (r *observedAgeRetention) syncRemoved() (err error) {
	for dir := range r.pendingSync {
		if syncErr := safefile.SyncDir(dir); syncErr != nil {
			err = errors.Join(err, fmt.Errorf("sync journal directory %s: %w", dir, syncErr))
			continue
		}
		delete(r.pendingSync, dir)
	}
	return err
}
