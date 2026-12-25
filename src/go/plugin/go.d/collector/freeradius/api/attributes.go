// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
)

const freeRADIUSVendorID = 11344

// The numbers of the FreeRADIUS vendor attributes. The names follow the dictionary, without the FreeRADIUS- prefix:
// https://github.com/FreeRADIUS/freeradius-server/blob/release_3_2_11/share/dictionary.freeradius
const (
	attrStatisticsType radius.Type = 127

	attrTotalAccessRequests        radius.Type = 128
	attrTotalAccessAccepts         radius.Type = 129
	attrTotalAccessRejects         radius.Type = 130
	attrTotalAccessChallenges      radius.Type = 131
	attrTotalAuthResponses         radius.Type = 132
	attrTotalAuthDuplicateRequests radius.Type = 133
	attrTotalAuthMalformedRequests radius.Type = 134
	attrTotalAuthInvalidRequests   radius.Type = 135
	attrTotalAuthDroppedRequests   radius.Type = 136
	attrTotalAuthUnknownTypes      radius.Type = 137

	attrTotalProxyAccessRequests        radius.Type = 138
	attrTotalProxyAccessAccepts         radius.Type = 139
	attrTotalProxyAccessRejects         radius.Type = 140
	attrTotalProxyAccessChallenges      radius.Type = 141
	attrTotalProxyAuthResponses         radius.Type = 142
	attrTotalProxyAuthDuplicateRequests radius.Type = 143
	attrTotalProxyAuthMalformedRequests radius.Type = 144
	attrTotalProxyAuthInvalidRequests   radius.Type = 145
	attrTotalProxyAuthDroppedRequests   radius.Type = 146
	attrTotalProxyAuthUnknownTypes      radius.Type = 147

	attrTotalAccountingRequests    radius.Type = 148
	attrTotalAccountingResponses   radius.Type = 149
	attrTotalAcctDuplicateRequests radius.Type = 150
	attrTotalAcctMalformedRequests radius.Type = 151
	attrTotalAcctInvalidRequests   radius.Type = 152
	attrTotalAcctDroppedRequests   radius.Type = 153
	attrTotalAcctUnknownTypes      radius.Type = 154

	attrTotalProxyAccountingRequests    radius.Type = 155
	attrTotalProxyAccountingResponses   radius.Type = 156
	attrTotalProxyAcctDuplicateRequests radius.Type = 157
	attrTotalProxyAcctMalformedRequests radius.Type = 158
	attrTotalProxyAcctInvalidRequests   radius.Type = 159
	attrTotalProxyAcctDroppedRequests   radius.Type = 160
	attrTotalProxyAcctUnknownTypes      radius.Type = 161
)

// statisticsTypeAll is the value All of FreeRADIUS-Statistics-Type.
const statisticsTypeAll = 0x1f

// addFreeRADIUSInteger adds a FreeRADIUS vendor attribute: its number, its length and its value inside a
// Vendor-Specific attribute (RFC 2865, section 5.26).
func addFreeRADIUSInteger(packet *radius.Packet, typ radius.Type, value uint32) error {
	attr := append(radius.Attribute{byte(typ), 6}, radius.NewInteger(value)...)
	vsa, err := radius.NewVendorSpecific(freeRADIUSVendorID, attr)
	if err != nil {
		return err
	}
	packet.Add(rfc2865.VendorSpecific_Type, vsa)
	return nil
}

// freeRADIUSAttributes returns the FreeRADIUS vendor attributes of the packet.
func freeRADIUSAttributes(packet *radius.Packet) radius.Attributes {
	var attrs radius.Attributes
	for _, avp := range packet.Attributes {
		if avp.Type != rfc2865.VendorSpecific_Type {
			continue
		}
		vendorID, value, err := radius.VendorSpecific(avp.Attribute)
		if err != nil || vendorID != freeRADIUSVendorID {
			continue
		}
		// One Vendor-Specific attribute can hold several vendor attributes, encoded like the attributes of a packet.
		vendorAttrs, err := radius.ParseAttributes(value)
		if err != nil {
			continue
		}
		attrs = append(attrs, vendorAttrs...)
	}
	return attrs
}
