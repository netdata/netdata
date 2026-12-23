// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

const journalSuffix = ".journal"

var verifyIndex = sdkjournal.VerifyIndex // replaced by tests that make a file unreadable

// chainPosition is the last number of a sequence of journal entries. Readers order the entries of one sequence by it.
type chainPosition struct {
	id     sdkjournal.UUID
	seqnum uint64
}

// continueIn makes the next journal file continue the sequence. The journal SDK does this for the files of the stream,
// so it is only needed when the newest file was set aside.
func (p chainPosition) continueIn(opts *sdkjournal.Options) {
	if next := p.seqnum + 1; p.seqnum > 0 && next > 0 {
		opts.SeqnumID, opts.HeadSeqnum = p.id, next
	}
}

// recoverOwnerStream checks the files that earlier writers left and sets damaged ones aside. A clean close archives the
// active file, so an active file is one that a crash, a failed writer or a killed process left behind.
//
// It returns the end of the sequence if that was in a file set aside. Every error other than damage is returned and
// changes nothing, because the file can be healthy: the disk is full, the file is in use, a permission is missing, the
// disk cannot read it, or a newer version wrote it.
func (s *sdkSink) recoverOwnerStream(
	ctx context.Context,
	dir, source string,
	uniqueRealtime bool,
) (chainPosition, error) {
	machineID := s.host.MachineID()
	machineDir := filepath.Join(dir, machineID.String())
	var lost chainPosition
	// A previous attempt may have set the file aside without creating
	// its successor. Sequence numbers are local to the current machine.
	for _, file := range s.damaged.kept {
		name := strings.TrimPrefix(filepath.Base(file.path), damagedPrefix)
		if strings.HasPrefix(name, source+journalSuffix+".") || strings.HasPrefix(name, source+"@") {
			lost.includeFile(machineDir, file.path)
		}
	}
	for {
		inventory, damage, err := inspectRecoveredStream(ctx, dir, source)
		if err != nil {
			return chainPosition{}, err
		}
		if uniqueRealtime {
			// A torn header can hide the inventory. In that case the
			// durable checkpoint protects previously confirmed cursors.
			if err := s.recoverOwnerCursor(dir, inventory.Files, damage); err != nil {
				return chainPosition{}, err
			}
		}
		if damage == nil {
			for _, file := range inventory.Files {
				if file.MachineID == machineID && file.TailSeqnum >= lost.seqnum {
					return chainPosition{}, nil
				}
			}
			return lost, nil
		}
		// A torn header can prevent inventory even when the sequence
		// fields are intact. Read them before the file leaves the stream.
		lost.includeFile(machineDir, damage.path)
		if err := s.damaged.setAside(damage.path, damage.err); err != nil {
			return chainPosition{}, err
		}
	}
}

type journalDamage struct {
	path string
	err  error
}

// inspectRecoveredStream returns the stream's files and the first damaged one. The inventory is empty if a damaged
// header prevents it.
func inspectRecoveredStream(
	ctx context.Context,
	dir, source string,
) (sdkjournal.RootRetentionInventory, *journalDamage, error) {
	inventory, err := sdkjournal.InspectRootRetention(dir, source)
	if err != nil {
		var fileErr *sdkjournal.RootRetentionFileError
		if errors.As(err, &fileErr) && fileErr.Damaged {
			return sdkjournal.RootRetentionInventory{}, &journalDamage{path: fileErr.Path, err: fileErr.Err}, nil
		}
		return sdkjournal.RootRetentionInventory{}, nil, fmt.Errorf("inspect journal stream %s: %w", dir, err)
	}
	for _, file := range inventory.Files {
		if !file.Active {
			continue
		}
		if err := verifyIndex(ctx, file.Path); err != nil {
			if isDamage(err) {
				return inventory, &journalDamage{path: file.Path, err: err}, nil
			}
			return sdkjournal.RootRetentionInventory{}, nil, fmt.Errorf("verify recovered journal %s: %w", file.Path, err)
		}
	}
	return inventory, nil, nil
}

// isDamage reports whether sdkjournal.VerifyIndex rejected the content of a file. It returns other errors when it could
// not judge the content.
func isDamage(err error) bool {
	var damage *sdkjournal.VerificationError
	return errors.As(err, &damage)
}

func (p *chainPosition) includeFile(machineDir, path string) {
	if filepath.Dir(path) == machineDir {
		if _, tail, err := readJournalHeader(path); err == nil {
			p.include(tail)
		}
	}
}

// Machine files use <source>@<id>-<head>-<time>.journal. A disposed file
// has an extra @<time>-<number> and a trailing tilde.
var machineJournalName = regexp.MustCompile(
	`^[[:xdigit:]]{32}-[[:xdigit:]]{1,16}-[[:xdigit:]]{1,16}` +
		`(?:\.journal|@[[:xdigit:]]{1,16}-[[:xdigit:]]{1,16}\.journal~)$`,
)

// openMachineLog reconciles the SDK's selected append target with our
// recovery scan. A sharing violation can clear between the two scans.
func (s *sdkSink) openMachineLog(ctx context.Context, dir string, cfg sdkjournal.LogConfig) (*sdkjournal.Log, error) {
	machineDir := filepath.Join(dir, cfg.Options.MachineID.String())
	var created bool
	cfg.Lifecycle = sdkjournal.LogLifecycleObserverFunc(func(event sdkjournal.LogLifecycleEvent) {
		if event.Type == sdkjournal.LogLifecycleCreated {
			created = true
		}
		s.observeArchive(event)
	})
	for {
		recovery, err := s.recoverMachineStream(ctx, machineDir, cfg.Source)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		openCfg := cfg
		recovery.lost.continueIn(&openCfg.Options)
		created = false
		log, err := newSDKLog(dir, openCfg)
		if err != nil {
			if s.inUse.resolve(err) == refusalSetAside {
				continue
			}
			return nil, err
		}
		path := log.ActivePath()
		if created || slices.Contains(recovery.verified, path) {
			return log, nil
		}
		// A previously unreadable file can be older than the recovered
		// tail or have a damaged index. Never append to it on this open.
		// Closing finalizes it in place. Rescan to establish the new tail.
		verifyErr := verifyIndex(ctx, path)
		closeErr := log.CloseWithoutRetention()
		if isDamage(verifyErr) {
			verifyErr = s.damaged.setAside(path, verifyErr)
		}
		if err := errors.Join(verifyErr, closeErr); err != nil {
			return nil, fmt.Errorf("finalize newly visible journal %s: %w", path, err)
		}
	}
}

type machineRecovery struct {
	verified []string
	lost     chainPosition
}

// A temporarily unreadable file can return alongside another active file,
// even with the same tail. Verify every possible append target.
func (s *sdkSink) recoverMachineStream(ctx context.Context, dir, source string) (machineRecovery, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return machineRecovery{}, nil
	}
	if err != nil {
		return machineRecovery{}, err
	}
	type activeFile struct {
		path string
		tail uint64
	}
	var active []activeFile
	var disposed chainPosition
	var newest uint64
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), source+"@")
		if !ok || !entry.Type().IsRegular() || !machineJournalName.MatchString(name) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		online, tail, err := readJournalHeader(path)
		if err != nil {
			continue // The SDK skips files without a readable header.
		}
		// Directory queries still read disposed files. Recover their tail
		// even if an earlier open failed just after the rename.
		if strings.HasSuffix(name, journalSuffix+"~") {
			disposed.include(tail)
			continue
		}
		if online {
			err := verifyIndex(ctx, path)
			switch {
			case err == nil:
				active = append(active, activeFile{path, tail.seqnum})
			case errors.Is(err, sdkjournal.ErrUnsupportedJournal):
				// The SDK replaces a file it cannot extend.
			case isDamage(err):
				if err := s.damaged.setAside(path, err); err != nil {
					return machineRecovery{}, err
				}
				disposed.include(tail)
				continue
			default:
				return machineRecovery{}, fmt.Errorf("verify recovered journal %s: %w", path, err)
			}
		}
		newest = max(newest, tail.seqnum)
	}

	// An opened writer uses its own next sequence number, overriding
	// HeadSeqnum. Finalize stale files in place before opening the log.
	var result machineRecovery
	for _, file := range active {
		if file.tail < max(newest, disposed.seqnum) {
			if err := archiveRecoveredFile(file.path); err != nil {
				return machineRecovery{}, fmt.Errorf("archive recovered journal %s: %w", file.path, err)
			}
		} else {
			result.verified = append(result.verified, file.path)
		}
	}
	if disposed.seqnum > newest {
		result.lost = disposed
	}
	return result, nil
}

func (p *chainPosition) include(tail chainPosition) {
	if tail.seqnum > p.seqnum {
		*p = tail
	}
}

func archiveRecoveredFile(path string) error {
	w, err := sdkjournal.Open(path)
	if err != nil {
		return err
	}
	if err := w.ArchiveTo(path); err != nil {
		return errors.Join(err, w.Close())
	}
	return nil
}

// readJournalHeader reads the start of the header, which is the same in every version of the format:
// https://systemd.io/JOURNAL_FILE_FORMAT/. The journal SDK has no function for a file whose content is damaged.
func readJournalHeader(path string) (online bool, tail chainPosition, err error) {
	const (
		signature        = "LPKSHHRH"
		stateOffset      = 16
		stateOnline      = 1
		seqnumIDOffset   = 72
		tailSeqnumOffset = 160
		size             = tailSeqnumOffset + 8
	)
	f, err := openJournalFile(path)
	if err != nil {
		return false, chainPosition{}, err
	}
	defer func() { _ = f.Close() }()
	var header [size]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return false, chainPosition{}, err
	}
	if string(header[:len(signature)]) != signature {
		return false, chainPosition{}, errors.New("not a journal file")
	}
	copy(tail.id[:], header[seqnumIDOffset:])
	tail.seqnum = binary.LittleEndian.Uint64(header[tailSeqnumOffset:])
	return header[stateOffset] == stateOnline, tail, nil
}

// forEachMachineFile visits the regular files with a prefix in every machine directory of a stream.
func forEachMachineFile(dir, prefix string, visit func(path string)) error {
	machines, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, machine := range machines {
		if !machine.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, machine.Name()))
		if err != nil {
			return err
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), prefix) && file.Type().IsRegular() {
				visit(filepath.Join(dir, machine.Name(), file.Name()))
			}
		}
	}
	return nil
}
