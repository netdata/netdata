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
	var lost chainPosition
	for {
		inventory, damage, err := inspectRecoveredStream(ctx, dir, source)
		if err != nil {
			return chainPosition{}, err
		}
		if uniqueRealtime {
			// This includes the damaged file. Later rows stay above the ones that readers have seen in it.
			if err := s.recoverOwnerCursor(dir, inventory.Files, damage); err != nil {
				return chainPosition{}, err
			}
		}
		if damage == nil {
			for _, file := range inventory.Files {
				if file.TailSeqnum >= lost.seqnum {
					return chainPosition{}, nil
				}
			}
			return lost, nil
		}
		for _, file := range inventory.Files {
			if file.Path == damage.path && file.TailSeqnum > lost.seqnum {
				lost = chainPosition{id: file.SeqnumID, seqnum: file.TailSeqnum}
			}
		}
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

// recoverMachineStream does the same as recoverOwnerStream for the chain of one machine. The journal SDK extends the
// file that it finds online, so this checks the same file.
func (s *sdkSink) recoverMachineStream(ctx context.Context, dir, source string) (chainPosition, error) {
	var lost chainPosition
	for {
		online, newest, err := findOnlineFile(dir, source)
		if err != nil {
			return chainPosition{}, err
		}
		if online.path == "" {
			if newest >= lost.seqnum {
				return chainPosition{}, nil
			}
			return lost, nil
		}
		err = verifyIndex(ctx, online.path)
		// The journal SDK replaces a file of a format that it cannot extend.
		if err == nil || errors.Is(err, sdkjournal.ErrUnsupportedJournal) {
			return chainPosition{}, nil
		}
		if !isDamage(err) {
			return chainPosition{}, fmt.Errorf("verify recovered journal %s: %w", online.path, err)
		}
		if err := s.damaged.setAside(online.path, err); err != nil {
			return chainPosition{}, err
		}
		if online.tail.seqnum > lost.seqnum {
			lost = online.tail
		}
	}
}

type onlineFile struct {
	path string
	tail chainPosition
}

// findOnlineFile returns the online file with the highest entry number and the highest number of all files. Like the
// journal SDK, it ignores files without a readable header.
func findOnlineFile(dir, source string) (online onlineFile, newest uint64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return onlineFile{}, 0, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), source+"@") || !strings.HasSuffix(entry.Name(), journalSuffix) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		isOnline, tail, err := readJournalHeader(path)
		if err != nil {
			continue
		}
		newest = max(newest, tail.seqnum)
		if isOnline && (online.path == "" || tail.seqnum > online.tail.seqnum) {
			online = onlineFile{path: path, tail: tail}
		}
	}
	return online, newest, nil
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
