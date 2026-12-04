// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestValidUnitID(t *testing.T) {
	tests := map[string]struct {
		id   string
		want bool
	}{
		"manual unit":         {id: "manual:core-switch", want: true},
		"hashed target":       {id: "target:3f2a9c", want: true},
		"16-letter type":      {id: strings.Repeat("a", 16) + ":x", want: true},
		"value with colons":   {id: "job:a:b:c", want: true},
		"longest identifier":  {id: "job:" + strings.Repeat("x", 251), want: true},
		"empty":               {id: ""},
		"no separator":        {id: "manual"},
		"empty type":          {id: ":value"},
		"empty value":         {id: "manual:"},
		"17-letter type":      {id: strings.Repeat("a", 17) + ":x"},
		"upper case type":     {id: "Manual:x"},
		"digit in type":       {id: "v2:x"},
		"identifier too long": {id: "job:" + strings.Repeat("x", 252)},
		"NUL in value":        {id: "job:a\x00b"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, ValidUnitID(tc.id))
		})
	}
}

func TestUnitValidate(t *testing.T) {
	valid := Unit{ID: "manual:a", Group: "dc1", Module: "snmp", Job: "core"}
	tests := map[string]struct {
		mutate  func(*Unit)
		wantErr bool
	}{
		"valid":             {mutate: func(*Unit) {}},
		"empty group":       {mutate: func(u *Unit) { u.Group = "" }},
		"bad identifier":    {mutate: func(u *Unit) { u.ID = "a" }, wantErr: true},
		"group too long":    {mutate: func(u *Unit) { u.Group = strings.Repeat("g", 65) }, wantErr: true},
		"empty module":      {mutate: func(u *Unit) { u.Module = "" }, wantErr: true},
		"module too long":   {mutate: func(u *Unit) { u.Module = strings.Repeat("m", 65) }, wantErr: true},
		"empty job":         {mutate: func(u *Unit) { u.Job = "" }, wantErr: true},
		"job too long":      {mutate: func(u *Unit) { u.Job = strings.Repeat("j", 256) }, wantErr: true},
		"NUL in job":        {mutate: func(u *Unit) { u.Job = "a\x00" }, wantErr: true},
		"longest job label": {mutate: func(u *Unit) { u.Job = strings.Repeat("j", 255) }},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			u := valid
			tc.mutate(&u)
			err := u.Validate()
			assert.Equal(t, tc.wantErr, err != nil, "err = %v", err)
			if err != nil {
				assert.True(t, errors.Is(err, ErrInvalidUnit))
			}
		})
	}
}

func TestReplyContractViolation(t *testing.T) {
	req := &Request{Items: []Item{{Unit: Unit{ID: "manual:a"}}, {Release: true, Unit: Unit{ID: "manual:b"}}}}
	good := Reply{ProviderInstance: 1, Lease: DefaultLease, Renew: DefaultRenew, Statuses: []Status{StatusOwned, StatusReleased}}
	tests := map[string]struct {
		mutate func(*Reply)
		want   string
	}{
		"valid":                    {mutate: func(*Reply) {}},
		"zero instance":            {mutate: func(r *Reply) { r.ProviderInstance = 0 }, want: "zero provider instance"},
		"zero lease":               {mutate: func(r *Reply) { r.Lease = 0 }, want: "lease"},
		"lease at the minimum":     {mutate: func(r *Reply) { r.Lease, r.Renew = MinLease, time.Second }},
		"lease below the minimum":  {mutate: func(r *Reply) { r.Lease, r.Renew = MinLease-time.Millisecond, time.Second }, want: "lease"},
		"lease in microseconds":    {mutate: func(r *Reply) { r.Lease = 2*time.Second + time.Microsecond }, want: "lease"},
		"lease beyond u32 ms":      {mutate: func(r *Reply) { r.Lease = 50 * 24 * time.Hour }, want: "lease"},
		"zero renewal":             {mutate: func(r *Reply) { r.Renew = 0 }, want: "renewal"},
		"renewal after lease":      {mutate: func(r *Reply) { r.Renew = r.Lease + time.Millisecond }, want: "renewal"},
		"too few statuses":         {mutate: func(r *Reply) { r.Statuses = r.Statuses[:1] }, want: "status count"},
		"unknown status":           {mutate: func(r *Reply) { r.Statuses[0] = StatusNone }, want: "unknown status"},
		"release answered owned":   {mutate: func(r *Reply) { r.Statuses[1] = StatusOwned }, want: "a release answered owned"},
		"renewal answered release": {mutate: func(r *Reply) { r.Statuses[0] = StatusReleased }, want: "a renewal answered released"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := good
			r.Statuses = append([]Status(nil), good.Statuses...)
			tc.mutate(&r)
			got := replyContractViolation(req, &r)
			if tc.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, tc.want)
			}
		})
	}
}
