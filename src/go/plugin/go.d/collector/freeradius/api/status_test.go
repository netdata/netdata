// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
)

func TestDecodeStatus(t *testing.T) {
	const (
		freeRADIUS  = 11344
		otherVendor = 9
	)
	type vendorSpecific struct {
		vendorID uint32
		value    radius.Attribute
	}
	requests := vendorSpecific{freeRADIUS, radius.Attribute{128, 6, 0, 0, 0, 7}}

	tests := map[string]struct {
		attrs   []vendorSpecific
		want    *Status
		wantErr error
	}{
		"several attributes in one Vendor-Specific attribute": {
			attrs: []vendorSpecific{
				{freeRADIUS, radius.Attribute{128, 6, 0, 0, 0, 7, 129, 6, 0, 0, 1, 0}},
			},
			want: &Status{
				Server: Traffic{
					AccessRequests: 7,
					AccessAccepts:  256,
				},
			},
		},
		"attributes of another vendor are ignored": {
			attrs: []vendorSpecific{
				{otherVendor, radius.Attribute{128, 6, 0, 0, 0, 1}},
				{otherVendor, radius.Attribute{129, 6, 0, 0, 0, 1}},
				requests,
			},
			want: &Status{
				Server: Traffic{
					AccessRequests: 7,
				},
			},
		},
		"malformed attributes are ignored": {
			attrs: []vendorSpecific{
				{freeRADIUS, radius.Attribute{129, 0, 0, 0, 0, 1}},
				{freeRADIUS, radius.Attribute{130, 60, 0, 0, 0, 1}},
				{freeRADIUS, radius.Attribute{131, 3, 1}},
				requests,
			},
			want: &Status{
				Server: Traffic{
					AccessRequests: 7,
				},
			},
		},
		"only attributes of another vendor": {
			attrs:   []vendorSpecific{{otherVendor, radius.Attribute{128, 6, 0, 0, 0, 1}}},
			wantErr: errNoStatistics,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resp := radius.New(radius.CodeAccessAccept, []byte(testSecret))
			for _, attr := range test.attrs {
				vsa, err := radius.NewVendorSpecific(attr.vendorID, attr.value)
				require.NoError(t, err)
				resp.Add(rfc2865.VendorSpecific_Type, vsa)
			}

			got, err := decodeStatus(resp)

			assert.ErrorIs(t, err, test.wantErr)
			assert.Equal(t, test.want, got)
		})
	}
}
