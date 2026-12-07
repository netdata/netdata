// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

type queryFile struct {
	path  string
	chain sdkjournal.UUID
	head  uint64
}

type queryView struct {
	files []queryFile
}

// QueryView identifies the files available to a Logs scan. CoverageAt refreshes
// the view on the writer after the scan, including any intervening rotation.
func (s *Store) QueryView() *queryView { return s.queryFiles.Load() }

func (s *Store) observeQueryFiles(files []sdkjournal.RootRetentionFile) {
	if len(files) > maxFileMarks {
		s.queryFiles.Store(nil)
		return
	}
	// The SDK walks machine directories and filenames in lexical order.
	// An append preserves the identity of a populated active file. Rotation
	// changes its name or replaces the chain head at the active pathname.
	current := s.QueryView()
	identity := func(file sdkjournal.RootRetentionFile) queryFile {
		return queryFile{path: file.Path, chain: file.SeqnumID, head: file.HeadSeqnum}
	}
	if current != nil && len(current.files) == len(files) {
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
	next := &queryView{files: make([]queryFile, len(files))}
	for i, file := range files {
		next.files[i] = identity(file)
	}
	s.queryFiles.Store(next)
}
