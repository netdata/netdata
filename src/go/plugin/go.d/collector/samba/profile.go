// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"errors"
	"strconv"
	"strings"
)

var errNoCounters = errors.New("smbstatus reported no counters (is Samba built with profiling support?)")

// profile holds the running totals of one smbstatus report. The keys are the names that Samba gives to the calls, such
// as pread and asys_pread for system calls, and read for SMB2 calls.
type profile struct {
	syscallCalls callTotals
	syscallBytes callTotals
	smb2Calls    callTotals
	smb2BytesIn  callTotals
	smb2BytesOut callTotals
}

type callTotals map[string]uint64

// parseProfile reads the output of `smbstatus -P`: one "<counter>: <total>" line for each counter. Which calls exist
// depends on the Samba version.
// https://github.com/samba-team/samba/blob/samba-4.23.0/source3/utils/status_profile.c (status_profile_dump)
func parseProfile(output []byte) (*profile, error) {
	p := &profile{
		syscallCalls: make(callTotals),
		syscallBytes: make(callTotals),
		smb2Calls:    make(callTotals),
		smb2BytesIn:  make(callTotals),
		smb2BytesOut: make(callTotals),
	}

	var found bool
	for line := range strings.Lines(string(output)) {
		counter, text, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		totals, call := p.find(counter)
		if totals == nil {
			continue
		}
		total, err := strconv.ParseUint(strings.TrimSpace(text), 10, 64)
		if err != nil {
			continue
		}
		totals[call] = total
		found = true
	}

	if !found {
		return nil, errNoCounters
	}
	return p, nil
}

// find returns the call that a counter belongs to and the totals that hold it, or nil if no chart shows the counter.
func (p *profile) find(counter string) (callTotals, string) {
	if name, ok := strings.CutPrefix(counter, "syscall_"); ok {
		if call, ok := strings.CutSuffix(name, "_count"); ok {
			return p.syscallCalls, call
		}
		if call, ok := strings.CutSuffix(name, "_bytes"); ok {
			return p.syscallBytes, call
		}
	}
	if name, ok := strings.CutPrefix(counter, "smb2_"); ok {
		// Since 4.23, Samba also counts the failed calls: smb2_read_failed_count is not a call named read_failed.
		if strings.HasSuffix(name, "_failed_count") {
			return nil, ""
		}
		if call, ok := strings.CutSuffix(name, "_count"); ok {
			return p.smb2Calls, call
		}
		if call, ok := strings.CutSuffix(name, "_inbytes"); ok {
			return p.smb2BytesIn, call
		}
		if call, ok := strings.CutSuffix(name, "_outbytes"); ok {
			return p.smb2BytesOut, call
		}
	}
	return nil, ""
}
