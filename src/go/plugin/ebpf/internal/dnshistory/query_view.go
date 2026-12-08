// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

type queryView struct {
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
	next := queryView{
		pathDigest:             digestFilePaths(len(files), func(i int) string { return files[i].Path }),
		identityDigest:         digestFileIdentities(files),
		pagingAmbiguousThrough: pagingAmbiguousThrough(files),
	}
	// Preserve pointer identity when a scan can still use the same file set.
	if current := s.QueryView(); current == nil || *current != next {
		published := next
		s.queryFiles.Store(&published)
	}
}

// MatchesFiles checks the paths from the SDK scan against the validated
// inventory. The SDK supplies both lists in lexical path order.
func (v *queryView) MatchesFiles(paths []string) bool {
	return v != nil && v.pathDigest == digestFilePaths(len(paths), func(i int) string { return paths[i] })
}

// The zero byte separates names and cannot occur in a filesystem path.
func digestFilePaths(count int, path func(int) string) [sha256.Size]byte {
	h := sha256.New()
	var name []byte
	for i := range count {
		name = append(name[:0], path(i)...)
		name = append(name, 0)
		h.Write(name)
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

// The chain and head stay stable on append and detect replacement at the
// same active path. Keep them independent of the paths reported by the scan.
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
