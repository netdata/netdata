// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

type queryFile struct {
	path  string
	chain sdkjournal.UUID
	head  uint64
}

type queryView struct {
	files                  []queryFile
	pathDigest             [sha256.Size]byte
	identityDigest         [sha256.Size]byte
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
		paths := digestFilePaths(len(files), func(i int) string { return files[i].Path })
		identities := digestFileIdentities(files)
		if current != nil && current.files == nil && current.pathDigest == paths &&
			current.identityDigest == identities && current.pagingAmbiguousThrough == ambiguousThrough {
			return
		}
		s.queryFiles.Store(&queryView{
			pathDigest:             paths,
			identityDigest:         identities,
			pagingAmbiguousThrough: ambiguousThrough,
		})
		return
	}
	// An append preserves the identity of a populated active file. Rotation
	// changes its name or replaces the chain head at the active pathname.
	identity := func(file sdkjournal.RootRetentionFile) queryFile {
		return queryFile{path: file.Path, chain: file.SeqnumID, head: file.HeadSeqnum}
	}
	if current != nil && current.files != nil && current.pagingAmbiguousThrough == ambiguousThrough && len(current.files) == len(files) {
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

// MatchesFiles checks the paths from the SDK scan against the validated
// inventory. The SDK supplies both lists in lexical path order.
func (v *queryView) MatchesFiles(paths []string) bool {
	if v == nil {
		return false
	}
	if v.files == nil {
		return v.pathDigest == digestFilePaths(len(paths), func(i int) string { return paths[i] })
	}
	if len(v.files) != len(paths) {
		return false
	}
	for i, file := range v.files {
		if file.path != paths[i] {
			return false
		}
	}
	return true
}

// The zero byte separates names and cannot occur in a filesystem path.
func digestFilePaths(count int, path func(int) string) [sha256.Size]byte {
	h := sha256.New()
	for i := range count {
		h.Write([]byte(path(i)))
		h.Write([]byte{0})
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

// Combine this digest with the ordered path digest to detect replacement at
// an active pathname without retaining a file record for every archive.
func digestFileIdentities(files []sdkjournal.RootRetentionFile) [sha256.Size]byte {
	h := sha256.New()
	var head [8]byte
	for i := range files {
		file := &files[i]
		binary.LittleEndian.PutUint64(head[:], file.HeadSeqnum)
		h.Write(file.SeqnumID[:])
		h.Write(head[:])
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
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
