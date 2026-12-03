// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const scopePacketMax = 65536

// A complete scan is the smallest unit a publisher can commit. A disconnect
// discards its unfinished packets. Both sockets carry metadata in one direction.
type classification struct {
	armed                  chan error
	role                   string
	readerPIDNS, readerTID uint32
	apps                   []appRow
	cgroups                []cgroupRow
	end                    uint64
	closed                 bool
}

type scopeFeed struct {
	messages <-chan classification
	close    func()
}

type scopePacket struct {
	Type  string          `json:"type"`
	PIDNS uint32          `json:"pidns"`
	TID   uint32          `json:"tid"`
	Time  uint64          `json:"time"`
	Rows  json.RawMessage `json:"rows"`
}

func readClassifications(ctx context.Context, role string, read func([]byte) (int, error), publish func(classification) error) error {
	var frame = classification{role: role}
	var reader bool
	buf := make([]byte, scopePacketMax+1)
	for ctx.Err() == nil {
		n, err := read(buf)
		if err != nil {
			return err
		}
		if n == 0 || n > scopePacketMax {
			return errors.New("invalid classification packet size")
		}
		var p scopePacket
		if err := json.Unmarshal(buf[:n], &p); err != nil {
			return err
		}
		switch p.Type {
		case "reader":
			if role != "apps" || reader || p.PIDNS == 0 || p.TID == 0 {
				return errors.New("invalid apps collection thread")
			}
			reader = true
			if err := publish(classification{role: role, readerPIDNS: p.PIDNS, readerTID: p.TID}); err != nil {
				return err
			}
		case "apps":
			if role != "apps" || !reader {
				return errors.New("apps rows without a reader")
			}
			var rows []appRow
			if err := json.Unmarshal(p.Rows, &rows); err != nil {
				return err
			}
			frame.apps = append(frame.apps, rows...)
		case "cgroups":
			if role != "cgroups" {
				return errors.New("unexpected cgroup rows")
			}
			var rows []cgroupRow
			if err := json.Unmarshal(p.Rows, &rows); err != nil {
				return err
			}
			frame.cgroups = append(frame.cgroups, rows...)
		case "end":
			if role == "apps" && (!reader || p.Time == 0) {
				return errors.New("incomplete apps scan")
			}
			frame.end = p.Time
			if err := publish(frame); err != nil {
				return err
			}
			frame = classification{role: role}
		default:
			return fmt.Errorf("unknown %s classification packet type", role)
		}
		if len(frame.apps)+len(frame.cgroups) > maxScopeEntries {
			return errors.New("scope classification scan exceeds the row limit")
		}
	}
	return ctx.Err()
}
