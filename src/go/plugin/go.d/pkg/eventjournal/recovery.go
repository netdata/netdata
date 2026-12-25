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
	"strconv"
	"strings"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

const journalSuffix = ".journal"

var verifyIndex = sdkjournal.VerifyIndex // replaced by tests that make a file unreadable

// chainPosition is the last number of a sequence of journal entries. Readers order the entries of one sequence by it.
type chainPosition struct {
	id           sdkjournal.UUID
	seqnum       uint64
	headRealtime uint64 // SDK tie-breaker for files with the same tail
}

// continueIn preserves the sequence even if the SDK cannot see the
// newest file when it scans again, for example after a sharing conflict.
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
			if err := lost.includeFile(machineDir, file.path); err != nil {
				return chainPosition{}, err
			}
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
		if err := lost.includeFile(machineDir, damage.path); err != nil {
			return chainPosition{}, err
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
		// The SDK reports malformed source-prefixed candidates too. Only
		// move files with names that this stream could have written.
		if errors.As(err, &fileErr) && fileErr.Damaged && ownerJournalName(filepath.Base(fileErr.Path), source) {
			return sdkjournal.RootRetentionInventory{}, &journalDamage{
				path: fileErr.Path,
				err:  fileErr.Err,
			}, nil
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

func (p *chainPosition) includeFile(machineDir, path string) error {
	if filepath.Dir(path) != machineDir {
		return nil
	}
	header, err := readJournalHeader(path, sequenceOnly)
	if err != nil {
		return fmt.Errorf("read journal sequence %s: %w", path, err)
	}
	p.include(header.chainPosition)
	return nil
}

// Machine files use <source>@<id>-<head>-<time>.journal. A disposed file
// has an extra @<time>-<number> and a trailing tilde.
var machineJournalName = regexp.MustCompile(
	`^[[:xdigit:]]{32}-[[:xdigit:]]{1,16}-[[:xdigit:]]{1,16}` +
		`(?:\.journal|@[[:xdigit:]]{1,16}-[[:xdigit:]]{1,16}\.journal~)$`,
)

// The stream lease excludes new writers. Check every possible append target
// before NewLog, which scans again and runs retention before returning.
// A file that is unreadable now may be visible on that second scan.
func (s *sdkSink) recoverMachineStream(ctx context.Context, dir, source string, checkSize bool) (chainPosition, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return chainPosition{}, nil
	}
	if err != nil {
		return chainPosition{}, err
	}
	type activeFile struct {
		path string
		tail uint64
	}
	need := chainHeader
	if checkSize {
		need = retentionHeaders
	}
	var active []activeFile
	var newest chainPosition
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), source+"@")
		if !ok || !entry.Type().IsRegular() || !machineJournalName.MatchString(name) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		header, err := readJournalHeader(path, need)
		if err != nil {
			return chainPosition{}, fmt.Errorf("read journal header %s: %w", path, err)
		}
		// Directory queries still read disposed files. Recover their tail
		// even if an earlier open failed just after the rename.
		newest.include(header.chainPosition)
		if strings.HasSuffix(name, journalSuffix+"~") {
			continue
		}
		if header.state == stateOnline {
			err := verifyIndex(ctx, path)
			switch {
			case err == nil:
				active = append(active, activeFile{path, header.seqnum})
			case errors.Is(err, sdkjournal.ErrUnsupportedJournal):
				// The SDK replaces a file it cannot extend.
			case isDamage(err):
				if err := s.damaged.setAside(path, err); err != nil {
					return chainPosition{}, err
				}
			default:
				return chainPosition{}, fmt.Errorf("verify recovered journal %s: %w", path, err)
			}
		}
	}

	// An opened writer uses its own next sequence number, overriding
	// HeadSeqnum. Finalize stale files in place before opening the log.
	for _, file := range active {
		if file.tail < newest.seqnum {
			if err := archiveRecoveredFile(file.path); err != nil {
				return chainPosition{}, fmt.Errorf("archive recovered journal %s: %w", file.path, err)
			}
		}
	}
	return newest, nil
}

func (p *chainPosition) include(tail chainPosition) {
	if tail.seqnum > p.seqnum || tail.seqnum == p.seqnum && tail.headRealtime > p.headRealtime {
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

type headerRequirement uint8

const (
	sequenceOnly     headerRequirement = iota // retained owner files are outside SDK retention
	chainHeader                               // the SDK reads the full header to select an append target
	retentionHeaders                          // byte retention also needs the last object header
)

// The states of a journal file.
const (
	stateOnline   = 1 // a writer has the file open, or did not close it
	stateArchived = 2 // the file gets no more entries
)

// journalHeader holds the header fields that recovery and scans need.
type journalHeader struct {
	chainPosition
	state        byte
	entries      uint64
	tailRealtime uint64
}

// empty reports whether the writer of the file has not added an entry yet.
func (h journalHeader) empty() bool {
	return h.state == stateOnline && h.entries == 0 && h.headRealtime == 0
}

// endsBefore reports whether every entry of the file has a journal time before usec, in a stream whose journal times
// only increase. Only an archived file can prove that: its writer stored the time of the last entry before it counted
// that entry, and nothing is added later. Other files, and times that cannot be right, have to be read. A wrong time that
// looks right is not detected: only damage to the disk leaves one, and Logs queries select files by the same time.
func (h journalHeader) endsBefore(usec uint64) bool {
	return h.state == stateArchived && 0 < h.headRealtime && h.headRealtime <= h.tailRealtime && h.tailRealtime < usec
}

// readJournalHeader preserves sequence fields even from damaged files.
// See https://systemd.io/JOURNAL_FILE_FORMAT/.
func readJournalHeader(path string, need headerRequirement) (journalHeader, error) {
	const (
		signature          = "LPKSHHRH"
		stateOffset        = 16
		seqnumIDOffset     = 72
		tailObjectOffset   = 136
		entriesOffset      = 152
		tailSeqnumOffset   = 160
		headRealtimeOffset = 184
		tailRealtimeOffset = 192
		headerSize         = 272
		objectHeaderSize   = 16
	)
	f, err := openJournalFile(path)
	if err != nil {
		return journalHeader{}, err
	}
	defer func() { _ = f.Close() }()
	var raw [headerSize]byte
	buf := raw[:]
	if need == sequenceOnly {
		buf = buf[:tailSeqnumOffset+8]
	}
	n, err := f.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return journalHeader{}, err
	}
	// The SDK cannot append to a file without a journal header. A torn
	// header may still contain the sequence fields needed for recovery.
	if n < tailSeqnumOffset+8 || string(raw[:len(signature)]) != signature {
		return journalHeader{}, nil
	}
	header := journalHeader{
		state:   raw[stateOffset],
		entries: binary.LittleEndian.Uint64(raw[entriesOffset:]),
	}
	copy(header.id[:], raw[seqnumIDOffset:])
	header.seqnum = binary.LittleEndian.Uint64(raw[tailSeqnumOffset:])
	if n >= tailRealtimeOffset+8 {
		header.headRealtime = binary.LittleEndian.Uint64(raw[headRealtimeOffset:])
		header.tailRealtime = binary.LittleEndian.Uint64(raw[tailRealtimeOffset:])
	}
	// Machine retention reads the last object header to exclude unused
	// preallocation. On a read error the SDK charges the whole file and
	// may delete healthy history. A short file is still handled as damage.
	if need == retentionHeaders && n == headerSize {
		offset := int64(binary.LittleEndian.Uint64(raw[tailObjectOffset:]))
		if offset > 0 {
			var object [objectHeaderSize]byte
			if _, err := f.ReadAt(object[:], offset); err != nil && !errors.Is(err, io.EOF) {
				return journalHeader{}, err
			}
		}
	}
	return header, nil
}

func machineDirectory(name string) bool {
	machine, err := sdkjournal.ParseUUID(name)
	return err == nil && machine != (sdkjournal.UUID{}) && machine.String() == name
}

// Strict owner archives use lowercase, fixed-width hexadecimal fields.
var ownerArchiveTail = regexp.MustCompile(`^[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{16}\.journal$`)

func ownerJournalName(name, source string) bool {
	if name == source+journalSuffix {
		return true
	}
	tail, ok := strings.CutPrefix(name, source+"@")
	return ok && ownerArchiveTail.MatchString(tail)
}

// Only the stream's own journal names with a decimal rename timestamp are
// eligible for cleanup. A matching prefix alone does not establish ownership.
func forEachSetAside(dir, source, prefix string, scope RetentionScope, visit func(string, int64)) error {
	return forEachMachineFile(dir, prefix, func(path string) {
		if !machineDirectory(filepath.Base(filepath.Dir(path))) {
			return
		}
		name := strings.TrimPrefix(filepath.Base(path), prefix)
		dot := strings.LastIndexByte(name, '.')
		if dot < 0 {
			return
		}
		nanos, err := strconv.ParseInt(name[dot+1:], 10, 64)
		if err != nil || nanos <= 0 || strconv.FormatInt(nanos, 10) != name[dot+1:] {
			return
		}
		name = name[:dot]
		if scope == MachineRetention {
			tail, ok := strings.CutPrefix(name, source+"@")
			if !ok || !machineJournalName.MatchString(tail) {
				return
			}
		} else if !ownerJournalName(name, source) {
			return
		}
		visit(path, nanos)
	})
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
