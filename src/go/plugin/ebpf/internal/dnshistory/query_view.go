// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

type queryFile struct {
	path  string
	chain sdkjournal.UUID
	head  uint64
}

type queryView struct {
	files                  []queryFile
	pagingAmbiguousThrough uint64
}

// QueryView identifies the recorder files available to a Logs scan. It is nil
// until the writer has opened the stream and inspected the retained files.
func (s *Store) QueryView() *queryView { return s.queryFiles.Load() }

// PagingAmbiguous reports whether a window could include duplicate journal
// timestamps. An observed time can never exceed its journal timestamp.
func (v *queryView) PagingAmbiguous(after uint64) bool {
	return v != nil && v.pagingAmbiguousThrough != 0 && after <= v.pagingAmbiguousThrough
}

func (s *Store) observeQueryFiles(files []sdkjournal.RootRetentionFile) {
	ambiguousThrough := pagingAmbiguousThrough(files)
	current := s.QueryView()
	if len(files) > maxFileMarks {
		if current == nil || current.files != nil || current.pagingAmbiguousThrough != ambiguousThrough {
			s.queryFiles.Store(&queryView{pagingAmbiguousThrough: ambiguousThrough})
		}
		return
	}
	// The SDK walks machine directories and filenames in lexical order.
	// An append preserves the identity of a populated active file. Rotation
	// changes its name or replaces the chain head at the active pathname.
	identity := func(file sdkjournal.RootRetentionFile) queryFile {
		return queryFile{path: file.Path, chain: file.SeqnumID, head: file.HeadSeqnum}
	}
	if current != nil && current.pagingAmbiguousThrough == ambiguousThrough && len(current.files) == len(files) {
		same := true
		for i, file := range files {
			if current.files[i] != identity(file) {
				same = false
				break
			}
		}
		if same {
			return
		}
	}
	next := &queryView{files: make([]queryFile, len(files)), pagingAmbiguousThrough: ambiguousThrough}
	for i, file := range files {
		next.files[i] = identity(file)
	}
	s.queryFiles.Store(next)
}

// IsQueryFile reports whether a path enumerated by the SDK is in the
// recorder's machine directories and follows its active or archive naming.
func (s *Store) IsQueryFile(path string) bool {
	machineDir := filepath.Dir(path)
	if filepath.Dir(machineDir) != s.dir {
		return false
	}
	base := filepath.Base(path)
	if base != Source+".journal" && !(strings.HasPrefix(base, Source+"@") && strings.HasSuffix(base, ".journal")) {
		return false
	}
	name := filepath.Base(machineDir)
	machine, err := sdkjournal.ParseUUID(name)
	return err == nil && machine != (sdkjournal.UUID{}) && machine.String() == name
}

func pagingAmbiguousThrough(files []sdkjournal.RootRetentionFile) uint64 {
	var first *sdkjournal.RootRetentionFile
	for i := range files {
		file := &files[i]
		if file.Entries == 0 {
			continue
		}
		if first == nil {
			first = file
			continue
		}
		if first.MachineID != file.MachineID || first.SeqnumID != file.SeqnumID {
			// Draft builds can leave competing chains with equal timestamps.
			// Disjoint file ranges prove the SDK's exclusive anchors are safe.
			return lastOverlappingJournalTime(files)
		}
	}
	return 0
}

func lastOverlappingJournalTime(files []sdkjournal.RootRetentionFile) uint64 {
	type journalRange struct{ head, tail uint64 }
	ranges := make([]journalRange, 0, len(files))
	for _, file := range files {
		if file.Entries > 0 {
			ranges = append(ranges, journalRange{file.HeadRealtime, file.TailRealtime})
		}
	}
	slices.SortFunc(ranges, func(a, b journalRange) int { return cmp.Compare(a.head, b.head) })
	var last, overlap uint64
	for _, r := range ranges {
		if r.head <= last {
			overlap = max(overlap, min(last, r.tail))
		}
		last = max(last, r.tail)
	}
	return overlap
}
